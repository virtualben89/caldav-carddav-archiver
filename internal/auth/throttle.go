// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"sync"
	"time"
)

// Limiter is an in-memory failure throttle per key (client IP, username):
// failures are counted in a sliding window; beyond Free failures each further
// failure blocks the key for an exponentially growing time (1s, 2s, 4s, ...
// capped at MaxBlock). The persistent account lockout lives in the database.
type Limiter struct {
	Window   time.Duration
	Free     int
	MaxBlock time.Duration
	Now      func() time.Time

	mu sync.Mutex
	m  map[string]*limEntry
}

type limEntry struct {
	fails []time.Time
	until time.Time
}

// NewLimiter returns a limiter with a 15 min window, 5 free failures and a
// 15 min maximum block.
func NewLimiter() *Limiter {
	return &Limiter{Window: 15 * time.Minute, Free: 5, MaxBlock: 15 * time.Minute, Now: time.Now, m: map[string]*limEntry{}}
}

// Blocked returns how long key is still blocked (0 = allowed).
func (l *Limiter) Blocked(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.m[key]; e != nil {
		if d := e.until.Sub(l.Now()); d > 0 {
			return d
		}
	}
	return 0
}

// Fail records a failure for key.
func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	if len(l.m) > 50_000 {
		l.sweep(now)
	}
	e := l.m[key]
	if e == nil {
		e = &limEntry{}
		l.m[key] = e
	}
	e.fails = prune(e.fails, now.Add(-l.Window))
	if len(e.fails) < 64 {
		e.fails = append(e.fails, now)
	}
	if over := len(e.fails) - l.Free; over > 0 {
		d := l.MaxBlock
		if over < 30 {
			d = min(time.Second<<(over-1), l.MaxBlock)
		}
		e.until = now.Add(d)
	}
}

// Reset forgets key (after a successful login).
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	delete(l.m, key)
	l.mu.Unlock()
}

func prune(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	return ts[i:]
}

func (l *Limiter) sweep(now time.Time) {
	for k, e := range l.m {
		if now.After(e.until) && len(prune(e.fails, now.Add(-l.Window))) == 0 {
			delete(l.m, k)
		}
	}
}
