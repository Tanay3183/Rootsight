package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Tanay3183/Rootsight/backend/internal/auth"
)

type fakeResolver struct {
	scopes map[string]ServiceScope // key: userID + ":" + serviceID
}

func (f *fakeResolver) ResolveService(_ context.Context, userID, serviceID string) (ServiceScope, error) {
	sc, ok := f.scopes[userID+":"+serviceID]
	if !ok {
		return ServiceScope{}, ErrForbidden
	}
	return sc, nil
}

func TestTenantIsolationAcrossSignals(t *testing.T) {
	authSvc := auth.NewService(nil, "test-secret-key-at-least-16")
	tokA, _ := authSvc.IssueToken("user-a", "a@example.com")

	var lastPromQ, lastLokiQ, lastTempoQ string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPromQ = r.URL.Query().Get("query")
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	}))
	defer prom.Close()

	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastLokiQ = r.URL.Query().Get("query")
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	}))
	defer loki.Close()

	tempo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/traces/") {
			_, _ = w.Write([]byte(`{"batches":[{"resource":{"attributes":[{"key":"rootsight.project_id","value":{"stringValue":"proj-b"}}]}}]}`))
			return
		}
		lastTempoQ = r.URL.Query().Get("q")
		_, _ = w.Write([]byte(`{"traces":[]}`))
	}))
	defer tempo.Close()

	resolver := &fakeResolver{scopes: map[string]ServiceScope{
		"user-a:svc-a": {ServiceID: "svc-a", ServiceName: "order-service", ProjectID: "p-a", ProjectSlug: "proj-a"},
		"user-b:svc-b": {ServiceID: "svc-b", ServiceName: "payment-service", ProjectID: "p-b", ProjectSlug: "proj-b"},
	}}
	mux := http.NewServeMux()
	NewService(resolver, authSvc, Config{PrometheusURL: prom.URL, LokiURL: loki.URL, TempoURL: tempo.URL}).RegisterRoutes(mux)

	get := func(path string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+tokA)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	// User A must never read User B's service across any signal
	for _, ep := range []string{"/api/v1/services/svc-b/metrics", "/api/v1/services/svc-b/logs", "/api/v1/services/svc-b/traces"} {
		if code := get(ep); code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d", ep, code)
		}
	}

	// Crafted query params cannot override server-injected project/service scope
	if code := get("/api/v1/services/svc-a/metrics?metric=request_rate&project_id=proj-b&service_name=payment-service"); code != http.StatusOK {
		t.Fatalf("metrics: expected 200, got %d", code)
	}
	if !strings.Contains(lastPromQ, `rootsight_project_id="proj-a"`) || strings.Contains(lastPromQ, "proj-b") {
		t.Fatalf("unexpected PromQL scope: %s", lastPromQ)
	}

	crafted := url.QueryEscape(`" } or {rootsight_project_id="proj-b"} |= "`)
	if code := get("/api/v1/services/svc-a/logs?q=" + crafted); code != http.StatusOK {
		t.Fatalf("logs: expected 200, got %d", code)
	}
	if !strings.HasPrefix(lastLokiQ, `{rootsight_project_id="proj-a",service_name="order-service"}`) {
		t.Fatalf("unexpected LogQL selector: %s", lastLokiQ)
	}

	if code := get("/api/v1/services/svc-a/traces"); code != http.StatusOK {
		t.Fatalf("traces search: expected 200, got %d", code)
	}
	if !strings.Contains(lastTempoQ, `resource.rootsight.project_id="proj-a"`) {
		t.Fatalf("unexpected TraceQL scope: %s", lastTempoQ)
	}

	// Guessing Project B's trace_id must be blocked with 404
	if code := get("/api/v1/services/svc-a/traces?trace_id=0123456789abcdef0123456789abcdef"); code != http.StatusNotFound {
		t.Fatalf("cross-tenant trace_id: expected 404, got %d", code)
	}
}
