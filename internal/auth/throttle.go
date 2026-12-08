// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"time"
)

// Throttle is the login failure backoff per key (client IP, username):
// failures are counted in a sliding window; beyond Free failures each further
// failure blocks the key for an exponentially growing time (1s, 2s, 4s, ...
// capped at MaxBlock), measured from the latest failure. The failure times
// live in the database (shared by all instances); the persistent account
// lockout is separate (users.locked_until).
type Throttle struct {
	Window   time.Duration
	Free     int
	MaxBlock time.Duration
}

// DefaultThrottle is a 15 min window, 5 free failures, 15 min maximum block.
var DefaultThrottle = Throttle{Window: 15 * time.Minute, Free: 5, MaxBlock: 15 * time.Minute}

// MaxTracked bounds the failures per key that matter (beyond it the block
// is at its cap anyway).
const MaxTracked = 64

// Blocked returns how long a key with the failure times fails (ascending)
// is still blocked at now (0 = allowed).
func (t Throttle) Blocked(fails []time.Time, now time.Time) time.Duration {
	if len(fails) == 0 {
		return 0
	}
	last := fails[len(fails)-1]
	n := 0
	for _, f := range fails {
		if f.After(last.Add(-t.Window)) {
			n++
		}
	}
	over := n - t.Free
	if over <= 0 {
		return 0
	}
	d := t.MaxBlock
	if over < 30 {
		d = min(time.Second<<(over-1), t.MaxBlock)
	}
	return max(0, last.Add(d).Sub(now))
}
