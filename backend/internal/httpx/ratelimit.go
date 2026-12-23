package httpx

import (
	"sync"
	"time"
)

type rateWindow struct {
	count   int
	resetAt time.Time
}

type RateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string]rateWindow
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{limit: limit, window: window, hits: make(map[string]rateWindow)}
}

func (l *RateLimiter) Allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.hits[key]
	if now.After(w.resetAt) {
		w = rateWindow{resetAt: now.Add(l.window)}
	}
	if w.count >= l.limit {
		return false
	}
	w.count++
	l.hits[key] = w
	return true
}
