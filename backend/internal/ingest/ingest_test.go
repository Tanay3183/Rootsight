package ingest

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tanay3183/Rootsight/backend/internal/apikey"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type fakeStore struct {
	keys map[string]KeyRecord
}

func (f *fakeStore) LookupByPrefix(_ context.Context, prefix string) (KeyRecord, error) {
	rec, ok := f.keys[prefix]
	if !ok {
		return KeyRecord{}, ErrKeyNotFound
	}
	return rec, nil
}

func (f *fakeStore) Touch(context.Context, string, string, []string) {}

func newTestTracePayload(attrs ...*commonpb.KeyValue) []byte {
	msg := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: attrs},
		}},
	}
	b, _ := proto.Marshal(msg)
	return b
}

func kv(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   k,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
	}
}

func TestGatewayStampsProjectAndOverwritesClientAttr(t *testing.T) {
	raw, prefix, hash, err := apikey.Generate("test-pepper")
	if err != nil {
		t.Fatal(err)
	}

	var forwarded *coltracepb.ExportTraceServiceRequest
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		forwarded = &coltracepb.ExportTraceServiceRequest{}
		if err := proto.Unmarshal(body, forwarded); err != nil {
			t.Errorf("collector unmarshal failed: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	store := &fakeStore{keys: map[string]KeyRecord{
		prefix: {ID: "k1", ProjectID: "p1", ProjectSlug: "project-alpha", KeyHash: hash},
	}}
	mux := http.NewServeMux()
	NewGateway(store, Config{CollectorURL: collector.URL, Pepper: "test-pepper"}).RegisterRoutes(mux)

	payload := newTestTracePayload(
		kv("service.name", "payment-service"),
		kv(ProjectAttrKey, "spoofed-project"),
		kv(ProjectAttrKey, "another-spoof"),
	)
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload))
	req.Header.Set("x-api-key", raw)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if forwarded == nil {
		t.Fatal("expected payload forwarded to collector")
	}

	count := 0
	for _, a := range forwarded.ResourceSpans[0].Resource.Attributes {
		if a.Key == ProjectAttrKey {
			count++
			if a.Value.GetStringValue() != "project-alpha" {
				t.Fatalf("expected stamped project-alpha, got %q", a.Value.GetStringValue())
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 %s attr, got %d", ProjectAttrKey, count)
	}
}

func TestGatewayAuthAndLimits(t *testing.T) {
	rawActive, prefixActive, hashActive, _ := apikey.Generate("test-pepper")
	rawRevoked, prefixRevoked, hashRevoked, _ := apikey.Generate("test-pepper")

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	store := &fakeStore{keys: map[string]KeyRecord{
		prefixActive:  {ID: "k1", ProjectID: "p1", ProjectSlug: "proj", KeyHash: hashActive},
		prefixRevoked: {ID: "k2", ProjectID: "p1", ProjectSlug: "proj", KeyHash: hashRevoked, Revoked: true},
	}}
	mux := http.NewServeMux()
	NewGateway(store, Config{CollectorURL: collector.URL, Pepper: "test-pepper", MaxBodyBytes: 512, RatePerMin: 1}).RegisterRoutes(mux)

	send := func(key string, body []byte) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	valid := newTestTracePayload(kv("service.name", "svc"))
	if code := send("", valid); code != http.StatusUnauthorized {
		t.Fatalf("missing key: expected 401, got %d", code)
	}
	if code := send(rawRevoked, valid); code != http.StatusForbidden {
		t.Fatalf("revoked key: expected 403, got %d", code)
	}
	if code := send(rawActive+"bad", valid); code != http.StatusUnauthorized {
		t.Fatalf("invalid key: expected 401, got %d", code)
	}
	oversized := newTestTracePayload(kv("big", strings.Repeat("a", 600)))
	if code := send(rawActive, oversized); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized payload: expected 413, got %d", code)
	}
	if code := send(rawActive, valid); code != http.StatusTooManyRequests {
		t.Fatalf("rate limit: expected 429, got %d", code)
	}
}
