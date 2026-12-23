package ingest

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/apikey"
	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	ProjectAttrKey   = "rootsight.project_id"
	maxResourceAttrs = 64
	maxAttrKeyLen    = 128
	maxAttrValLen    = 512
)

var (
	ErrKeyNotFound = errors.New("api key not found")
	errBadAttrs    = errors.New("resource attribute limit exceeded")
)

type KeyRecord struct {
	ID          string
	ProjectID   string
	ProjectSlug string
	KeyHash     string
	Revoked     bool
}

type KeyStore interface {
	LookupByPrefix(ctx context.Context, prefix string) (KeyRecord, error)
	Touch(ctx context.Context, keyID, projectID string, serviceNames []string)
}

type PostgresKeyStore struct{ db *pgxpool.Pool }

func NewPostgresKeyStore(db *pgxpool.Pool) *PostgresKeyStore { return &PostgresKeyStore{db: db} }

func (s *PostgresKeyStore) LookupByPrefix(ctx context.Context, prefix string) (KeyRecord, error) {
	var rec KeyRecord
	var revokedAt *time.Time
	err := s.db.QueryRow(ctx,
		`SELECT k.id, k.project_id, p.slug, k.key_hash, k.revoked_at
		 FROM api_keys k JOIN projects p ON p.id = k.project_id
		 WHERE k.prefix = $1`, prefix,
	).Scan(&rec.ID, &rec.ProjectID, &rec.ProjectSlug, &rec.KeyHash, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return KeyRecord{}, ErrKeyNotFound
	}
	rec.Revoked = revokedAt != nil
	return rec, err
}

func (s *PostgresKeyStore) Touch(ctx context.Context, keyID, projectID string, serviceNames []string) {
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = s.db.Exec(tctx, `UPDATE api_keys SET last_used_at = now() WHERE id = $1`, keyID)
	for _, name := range serviceNames {
		_, _ = s.db.Exec(tctx,
			`UPDATE services SET last_seen_at = now() WHERE project_id = $1 AND name = $2`,
			projectID, name,
		)
	}
}

type Config struct {
	CollectorURL string
	Pepper       string
	MaxBodyBytes int64
	RatePerMin   int
}

type Gateway struct {
	store     KeyStore
	client    *http.Client
	collector string
	pepper    string
	maxBody   int64
	limiter   *httpx.RateLimiter
}

func NewGateway(store KeyStore, cfg Config) *Gateway {
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 2 << 20
	}
	if cfg.RatePerMin <= 0 {
		cfg.RatePerMin = 600
	}
	return &Gateway{
		store:     store,
		client:    &http.Client{Timeout: 10 * time.Second},
		collector: strings.TrimRight(cfg.CollectorURL, "/"),
		pepper:    cfg.Pepper,
		maxBody:   cfg.MaxBodyBytes,
		limiter:   httpx.NewRateLimiter(cfg.RatePerMin, time.Minute),
	}
}

func (g *Gateway) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, r *http.Request) {
		g.handle(w, r, "/v1/traces", &coltracepb.ExportTraceServiceRequest{})
	})
	mux.HandleFunc("POST /v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		g.handle(w, r, "/v1/metrics", &colmetricspb.ExportMetricsServiceRequest{})
	})
	mux.HandleFunc("POST /v1/logs", func(w http.ResponseWriter, r *http.Request) {
		g.handle(w, r, "/v1/logs", &collogspb.ExportLogsServiceRequest{})
	})
}

func (g *Gateway) handle(w http.ResponseWriter, r *http.Request, path string, msg proto.Message) {
	rec, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	if !g.limiter.Allow(rec.ID) {
		httpx.WriteError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	body, err := g.readBody(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		err = protojson.Unmarshal(body, msg)
	} else {
		err = proto.Unmarshal(body, msg)
	}
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid otlp payload")
		return
	}

	services, err := stampMessage(msg, rec.ProjectSlug)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	out, err := proto.Marshal(msg)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "failed to encode payload")
		return
	}
	if err := g.forward(r.Context(), path, out); err != nil {
		httpx.WriteError(w, http.StatusBadGateway, "collector unavailable")
		return
	}
	go g.store.Touch(context.Background(), rec.ID, rec.ProjectID, services)
	w.WriteHeader(http.StatusOK)
}

func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (KeyRecord, bool) {
	raw := strings.TrimSpace(r.Header.Get("x-api-key"))
	if raw == "" {
		raw, _ = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		raw = strings.TrimSpace(raw)
	}
	prefix, err := apikey.ParsePrefix(raw)
	if err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "missing or invalid api key")
		return KeyRecord{}, false
	}
	rec, err := g.store.LookupByPrefix(r.Context(), prefix)
	if errors.Is(err, ErrKeyNotFound) {
		httpx.WriteError(w, http.StatusUnauthorized, "invalid api key")
		return KeyRecord{}, false
	}
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "auth lookup failed")
		return KeyRecord{}, false
	}
	if rec.Revoked {
		httpx.WriteError(w, http.StatusForbidden, "api key revoked")
		return KeyRecord{}, false
	}
	if !apikey.Verify(rec.KeyHash, raw, g.pepper) {
		httpx.WriteError(w, http.StatusUnauthorized, "invalid api key")
		return KeyRecord{}, false
	}
	return rec, true
}

func (g *Gateway) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, g.maxBody)
	defer limited.Close()

	var reader io.Reader = limited
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(limited)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = io.LimitReader(gz, g.maxBody+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > g.maxBody {
		return nil, &http.MaxBytesError{Limit: g.maxBody}
	}
	return data, nil
}

func (g *Gateway) forward(ctx context.Context, path string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.collector+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return errors.New("collector rejected payload")
	}
	return nil
}

func stampMessage(msg proto.Message, projectSlug string) ([]string, error) {
	var resources []*resourcepb.Resource
	switch m := msg.(type) {
	case *coltracepb.ExportTraceServiceRequest:
		for _, rs := range m.ResourceSpans {
			if rs.Resource == nil {
				rs.Resource = &resourcepb.Resource{}
			}
			resources = append(resources, rs.Resource)
		}
	case *colmetricspb.ExportMetricsServiceRequest:
		for _, rm := range m.ResourceMetrics {
			if rm.Resource == nil {
				rm.Resource = &resourcepb.Resource{}
			}
			resources = append(resources, rm.Resource)
		}
	case *collogspb.ExportLogsServiceRequest:
		for _, rl := range m.ResourceLogs {
			if rl.Resource == nil {
				rl.Resource = &resourcepb.Resource{}
			}
			resources = append(resources, rl.Resource)
		}
	}

	seen := map[string]struct{}{}
	for _, res := range resources {
		svc, err := stampProject(res, projectSlug)
		if err != nil {
			return nil, err
		}
		if svc != "" {
			seen[svc] = struct{}{}
		}
	}
	services := make([]string, 0, len(seen))
	for s := range seen {
		services = append(services, s)
	}
	return services, nil
}

// stampProject strips any client-supplied project id and stamps the key's resolved project slug.
func stampProject(res *resourcepb.Resource, projectSlug string) (string, error) {
	if len(res.Attributes) > maxResourceAttrs {
		return "", errBadAttrs
	}
	filtered := res.Attributes[:0]
	serviceName := ""
	for _, kv := range res.Attributes {
		if len(kv.Key) > maxAttrKeyLen || (kv.Value != nil && len(kv.Value.GetStringValue()) > maxAttrValLen) {
			return "", errBadAttrs
		}
		if kv.Key == ProjectAttrKey {
			continue
		}
		if kv.Key == "service.name" {
			serviceName = kv.Value.GetStringValue()
		}
		filtered = append(filtered, kv)
	}
	res.Attributes = append(filtered, &commonpb.KeyValue{
		Key:   ProjectAttrKey,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: projectSlug}},
	})
	return serviceName, nil
}
