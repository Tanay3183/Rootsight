package fault

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"runtime"
	"sync"
	"time"
)

type Config struct {
	DelayMs   int     `json:"delay_ms"`
	DBDelayMs int     `json:"db_delay_ms"`
	ErrorRate float64 `json:"error_rate"`
	MemoryMB  int     `json:"memory_mb"`
}

type Controller struct {
	mu      sync.RWMutex
	cfg     Config
	ballast [][]byte
}

func NewController() *Controller {
	return &Controller{}
}

func (c *Controller) Snapshot() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

func (c *Controller) Update(next Config) {
	if next.DelayMs < 0 {
		next.DelayMs = 0
	}
	if next.DBDelayMs < 0 {
		next.DBDelayMs = 0
	}
	if next.ErrorRate < 0 {
		next.ErrorRate = 0
	} else if next.ErrorRate > 1 {
		next.ErrorRate = 1
	}
	if next.MemoryMB < 0 {
		next.MemoryMB = 0
	} else if next.MemoryMB > 512 {
		next.MemoryMB = 512
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = next
	if next.MemoryMB == 0 {
		c.ballast = nil
		runtime.GC()
		return
	}
	// Touch every page so allocated heap shows up in runtime memory metrics
	c.ballast = make([][]byte, next.MemoryMB)
	for i := range c.ballast {
		buf := make([]byte, 1024*1024)
		for j := 0; j < len(buf); j += 4096 {
			buf[j] = 1
		}
		c.ballast[i] = buf
	}
}

func (c *Controller) WaitHTTPDelay(ctx context.Context) error {
	ms := c.Snapshot().DelayMs
	return sleepContext(ctx, time.Duration(ms)*time.Millisecond)
}

func (c *Controller) WaitDBDelay(ctx context.Context) error {
	ms := c.Snapshot().DBDelayMs
	return sleepContext(ctx, time.Duration(ms)*time.Millisecond)
}

func (c *Controller) ShouldFail() bool {
	rate := c.Snapshot().ErrorRate
	return rate > 0 && rand.Float64() < rate
}

func (c *Controller) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(c.Snapshot())
		case http.MethodPost:
			var next Config
			if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
				http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
				return
			}
			c.Update(next)
			_ = json.NewEncoder(w).Encode(c.Snapshot())
		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
