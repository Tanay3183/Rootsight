package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/auth"
	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrForbidden = errors.New("forbidden")
	ErrBadID     = errors.New("invalid id format")
	hexIDPattern = regexp.MustCompile(`^[a-fA-F0-9]{16,64}$`)
	stepPattern  = regexp.MustCompile(`^[1-9][0-9]*[smh]$`)
	allowedSevs  = map[string]bool{"DEBUG": true, "INFO": true, "WARN": true, "ERROR": true}
)

type ServiceScope struct {
	ServiceID   string
	ServiceName string
	ProjectID   string
	ProjectSlug string
}

type Resolver interface {
	ResolveService(ctx context.Context, userID, serviceID string) (ServiceScope, error)
}

type PostgresResolver struct{ db *pgxpool.Pool }

func NewPostgresResolver(db *pgxpool.Pool) *PostgresResolver { return &PostgresResolver{db: db} }

func (p *PostgresResolver) ResolveService(ctx context.Context, userID, serviceID string) (ServiceScope, error) {
	var sc ServiceScope
	err := p.db.QueryRow(ctx,
		`SELECT s.id, s.name, p.id, p.slug
		 FROM services s
		 JOIN projects p ON p.id = s.project_id
		 JOIN memberships m ON m.org_id = p.org_id
		 WHERE s.id = $1 AND m.user_id = $2`,
		serviceID, userID,
	).Scan(&sc.ServiceID, &sc.ServiceName, &sc.ProjectID, &sc.ProjectSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return ServiceScope{}, ErrForbidden
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return ServiceScope{}, ErrBadID
	}
	return sc, err
}

type Config struct {
	PrometheusURL string
	LokiURL       string
	TempoURL      string
}

type Service struct {
	resolver Resolver
	auth     *auth.Service
	client   *http.Client
	promURL  string
	lokiURL  string
	tempoURL string
}

func NewService(resolver Resolver, authSvc *auth.Service, cfg Config) *Service {
	return &Service{
		resolver: resolver,
		auth:     authSvc,
		client:   &http.Client{Timeout: 10 * time.Second},
		promURL:  strings.TrimRight(cfg.PrometheusURL, "/"),
		lokiURL:  strings.TrimRight(cfg.LokiURL, "/"),
		tempoURL: strings.TrimRight(cfg.TempoURL, "/"),
	}
}

func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	wrap := s.auth.RequireAuth
	mux.Handle("GET /api/v1/services/{id}/metrics", wrap(http.HandlerFunc(s.handleMetrics)))
	mux.Handle("GET /api/v1/services/{id}/logs", wrap(http.HandlerFunc(s.handleLogs)))
	mux.Handle("GET /api/v1/services/{id}/traces", wrap(http.HandlerFunc(s.handleTraces)))
}

func (s *Service) handleMetrics(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.authorize(w, r)
	if !ok {
		return
	}
	start, end, ok := parseRange(w, r)
	if !ok {
		return
	}
	step := r.URL.Query().Get("step")
	if step == "" {
		step = "30s"
	} else if !stepPattern.MatchString(step) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid step")
		return
	}

	metric := r.URL.Query().Get("metric")
	if metric == "" {
		metric = "request_rate"
	}
	// Never accept raw PromQL from users; always inject server-resolved tenancy labels
	sel := fmt.Sprintf(`rootsight_project_id=%s,service_name=%s`, strconv.Quote(scope.ProjectSlug), strconv.Quote(scope.ServiceName))
	var query string
	switch metric {
	case "request_rate":
		query = fmt.Sprintf(`sum(rate(http_server_request_duration_seconds_count{%s}[1m]))`, sel)
	case "error_rate":
		query = fmt.Sprintf(`sum(rate(http_server_request_duration_seconds_count{%s,http_response_status_code=~"5.."}[1m])) / clamp_min(sum(rate(http_server_request_duration_seconds_count{%s}[1m])), 1e-9)`, sel, sel)
	case "p50_latency", "p95_latency", "p99_latency":
		q := map[string]string{"p50_latency": "0.50", "p95_latency": "0.95", "p99_latency": "0.99"}[metric]
		query = fmt.Sprintf(`histogram_quantile(%s, sum by (le) (rate(http_server_request_duration_seconds_bucket{%s}[5m])))`, q, sel)
	case "memory":
		query = fmt.Sprintf(`max(go_memory_used_bytes{%s})`, sel)
	case "cpu":
		query = fmt.Sprintf(`sum(rate(process_cpu_seconds_total{%s}[1m]))`, sel)
	default:
		httpx.WriteError(w, http.StatusBadRequest, "unsupported metric")
		return
	}

	u := s.promURL + "/api/v1/query_range?" + url.Values{
		"query": {query},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"step":  {step},
	}.Encode()
	s.proxyJSON(w, r.Context(), u, "metrics backend unavailable")
}

func (s *Service) handleLogs(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.authorize(w, r)
	if !ok {
		return
	}
	start, end, ok := parseRange(w, r)
	if !ok {
		return
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)

	logql := fmt.Sprintf(`{rootsight_project_id=%s,service_name=%s}`, strconv.Quote(scope.ProjectSlug), strconv.Quote(scope.ServiceName))
	if sev := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("severity"))); sev != "" {
		if !allowedSevs[sev] {
			httpx.WriteError(w, http.StatusBadRequest, "invalid severity")
			return
		}
		logql += fmt.Sprintf(` | severity_text=%s`, strconv.Quote(sev))
	}
	if traceID := strings.TrimSpace(r.URL.Query().Get("trace_id")); traceID != "" {
		if !hexIDPattern.MatchString(traceID) {
			httpx.WriteError(w, http.StatusBadRequest, "invalid trace_id")
			return
		}
		logql += fmt.Sprintf(` |= %s`, strconv.Quote(traceID))
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		logql += fmt.Sprintf(` |= %s`, strconv.Quote(q))
	}

	u := s.lokiURL + "/loki/api/v1/query_range?" + url.Values{
		"query":     {logql},
		"start":     {strconv.FormatInt(start.UnixNano(), 10)},
		"end":       {strconv.FormatInt(end.UnixNano(), 10)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"backward"},
	}.Encode()
	s.proxyJSON(w, r.Context(), u, "logs backend unavailable")
}

func (s *Service) handleTraces(w http.ResponseWriter, r *http.Request) {
	scope, ok := s.authorize(w, r)
	if !ok {
		return
	}
	if traceID := strings.TrimSpace(r.URL.Query().Get("trace_id")); traceID != "" {
		if !hexIDPattern.MatchString(traceID) {
			httpx.WriteError(w, http.StatusBadRequest, "invalid trace_id")
			return
		}
		s.fetchScopedTrace(w, r.Context(), traceID, scope.ProjectSlug)
		return
	}

	start, end, ok := parseRange(w, r)
	if !ok {
		return
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 20, 100)
	traceQL := fmt.Sprintf(`{resource.rootsight.project_id=%s && resource.service.name=%s}`, strconv.Quote(scope.ProjectSlug), strconv.Quote(scope.ServiceName))
	u := s.tempoURL + "/api/search?" + url.Values{
		"q":     {traceQL},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"limit": {strconv.Itoa(limit)},
	}.Encode()
	s.proxyJSON(w, r.Context(), u, "traces backend unavailable")
}

// fetchScopedTrace blocks cross-tenant trace access even if a caller guesses another project's trace_id.
func (s *Service) fetchScopedTrace(w http.ResponseWriter, ctx context.Context, traceID, projectSlug string) {
	body, err := s.get(ctx, s.tempoURL+"/api/traces/"+traceID)
	if err != nil {
		httpx.WriteError(w, http.StatusBadGateway, "traces backend unavailable")
		return
	}
	if !traceBelongsToProject(body, projectSlug) {
		httpx.WriteError(w, http.StatusNotFound, "trace not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func traceBelongsToProject(raw []byte, projectSlug string) bool {
	var payload struct {
		Batches []struct {
			Resource struct {
				Attributes []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue string `json:"stringValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
		} `json:"batches"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	for _, b := range payload.Batches {
		for _, a := range b.Resource.Attributes {
			if a.Key == "rootsight.project_id" && a.Value.StringValue == projectSlug {
				return true
			}
		}
	}
	return false
}

func (s *Service) authorize(w http.ResponseWriter, r *http.Request) (ServiceScope, bool) {
	userID, _ := auth.UserIDFromContext(r.Context())
	scope, err := s.resolver.ResolveService(r.Context(), userID, r.PathValue("id"))
	if errors.Is(err, ErrBadID) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid service id")
		return ServiceScope{}, false
	}
	if errors.Is(err, ErrForbidden) {
		httpx.WriteError(w, http.StatusForbidden, "forbidden")
		return ServiceScope{}, false
	}
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return ServiceScope{}, false
	}
	return scope, true
}

func (s *Service) proxyJSON(w http.ResponseWriter, ctx context.Context, targetURL, errMsg string) {
	body, err := s.get(ctx, targetURL)
	if err != nil {
		httpx.WriteError(w, http.StatusBadGateway, errMsg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Service) get(ctx context.Context, targetURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, errors.New("upstream error")
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func parseRange(w http.ResponseWriter, r *http.Request) (time.Time, time.Time, bool) {
	end := time.Now()
	if raw := r.URL.Query().Get("end"); raw != "" {
		t, err := parseTime(raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid end time")
			return time.Time{}, time.Time{}, false
		}
		end = t
	}
	start := end.Add(-time.Hour)
	if raw := r.URL.Query().Get("start"); raw != "" {
		t, err := parseTime(raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid start time")
			return time.Time{}, time.Time{}, false
		}
		start = t
	}
	if !start.Before(end) {
		httpx.WriteError(w, http.StatusBadRequest, "start must be before end")
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}

func parseTime(raw string) (time.Time, error) {
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(secs, 0), nil
	}
	return time.Parse(time.RFC3339, raw)
}

func parseLimit(raw string, fallback, maxVal int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return min(n, maxVal)
}
