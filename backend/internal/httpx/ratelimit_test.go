package httpx

import (
	"testing"
	"time"
)

func TestRateLimiter(t *testing.T) {
	l := NewRateLimiter(2, 50*time.Millisecond)
	if !l.Allow("1.2.3.4") || !l.Allow("1.2.3.4") {
		t.Fatal("expected first two requests to pass")
	}
	if l.Allow("1.2.3.4") {
		t.Fatal("expected third request to be blocked")
	}
	time.Sleep(60 * time.Millisecond)
	if !l.Allow("1.2.3.4") {
		t.Fatal("expected request to pass after window reset")
	}
}
