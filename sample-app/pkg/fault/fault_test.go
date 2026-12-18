package fault

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestControllerBoundsAndHTTP(t *testing.T) {
	c := NewController()

	body := bytes.NewBufferString(`{"delay_ms":-10,"db_delay_ms":250,"error_rate":1.5,"memory_mb":1}`)
	req := httptest.NewRequest(http.MethodPost, "/admin/fault", body)
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var got Config
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.DelayMs != 0 || got.DBDelayMs != 250 || got.ErrorRate != 1 || got.MemoryMB != 1 {
		t.Fatalf("unexpected clamped config: %+v", got)
	}
	if !c.ShouldFail() {
		t.Fatalf("expected ShouldFail() true when error_rate == 1")
	}

	c.Update(Config{})
	if c.ShouldFail() {
		t.Fatalf("expected ShouldFail() false after reset")
	}
}
