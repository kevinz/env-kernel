package providergate

import (
	"sync"
	"time"

	"envkernel.io/examples/env-kernel-service-binding/internal/model"
)

type bindingWindow struct {
	hits   []time.Time
	active int64
}

// Limiter implements a per-binding in-memory 60-second sliding-window RPM and
// concurrency limiter. Single-replica POC only (see README honest boundaries).
type Limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	windows map[string]*bindingWindow
}

// NewLimiter creates a Limiter with an injectable clock.
func NewLimiter(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		now:     now,
		windows: make(map[string]*bindingWindow),
	}
}

// Acquire checks quota for key and reserves one concurrent slot. When allowed
// is true, the caller must invoke release() when request handling finishes.
func (l *Limiter) Acquire(key string, quota model.QuotaSpec) (allowed bool, retryAfterSec int64, release func()) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-time.Minute)

	w, ok := l.windows[key]
	if !ok {
		w = &bindingWindow{}
		l.windows[key] = w
	}

	// Drop hits outside the 60s window.
	kept := w.hits[:0]
	for _, t := range w.hits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	w.hits = kept

	if quota.MaxConcurrent > 0 && w.active >= quota.MaxConcurrent {
		return false, 1, func() {}
	}
	if quota.RequestsPerMinute > 0 && int64(len(w.hits)) >= quota.RequestsPerMinute {
		wait := int64(time.Until(w.hits[0].Add(time.Minute)).Seconds()) + 1
		if l.now != nil {
			diff := w.hits[0].Add(time.Minute).Sub(now)
			wait = int64(diff.Seconds()) + 1
		}
		if wait < 1 {
			wait = 1
		}
		return false, wait, func() {}
	}

	w.hits = append(w.hits, now)
	w.active++
	var once sync.Once
	return true, 0, func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if w.active > 0 {
				w.active--
			}
		})
	}
}
