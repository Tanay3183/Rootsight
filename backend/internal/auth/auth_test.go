package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPasswordHashAndCheck(t *testing.T) {
	hash, err := HashPassword("s3cr3t-password")
	if err != nil {
		t.Fatalf("hash failed: %v", err)
	}
	if !CheckPassword(hash, "s3cr3t-password") {
		t.Fatal("expected valid password to pass")
	}
	if CheckPassword(hash, "wrong-password") {
		t.Fatal("expected wrong password to fail")
	}
}

func TestTokenIssueParseAndTamper(t *testing.T) {
	svc := NewService(nil, "test-secret-key-at-least-16")
	tok, err := svc.IssueToken("user-123", "dev@example.com")
	if err != nil {
		t.Fatalf("issue failed: %v", err)
	}
	claims, err := svc.ParseToken(tok)
	if err != nil || claims.Subject != "user-123" || claims.Email != "dev@example.com" {
		t.Fatalf("unexpected claims: %+v err=%v", claims, err)
	}

	other := NewService(nil, "different-secret-key-12345")
	if _, err := other.ParseToken(tok); err == nil {
		t.Fatal("expected token signed with different secret to fail")
	}
}

func TestRequireAuthMiddleware(t *testing.T) {
	svc := NewService(nil, "test-secret-key-at-least-16")
	tok, _ := svc.IssueToken("user-42", "u@example.com")

	handler := svc.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := UserIDFromContext(r.Context())
		if !ok || id != "user-42" {
			t.Fatalf("expected user-42 in ctx, got %q (%v)", id, ok)
		}
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d", rec.Code)
	}
}

func TestRateLimiter(t *testing.T) {
	l := newRateLimiter(2, 50*time.Millisecond)
	if !l.allow("1.2.3.4") || !l.allow("1.2.3.4") {
		t.Fatal("expected first two requests to pass")
	}
	if l.allow("1.2.3.4") {
		t.Fatal("expected third request to be blocked")
	}
	time.Sleep(60 * time.Millisecond)
	if !l.allow("1.2.3.4") {
		t.Fatal("expected request to pass after window reset")
	}
}
