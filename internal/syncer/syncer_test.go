// SPDX-License-Identifier: AGPL-3.0-only

package syncer

import (
	"testing"
	"time"
)

func TestFullDue(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		last     time.Time
		interval time.Duration
		want     bool
	}{
		{"never done", time.Time{}, time.Hour, true},
		{"recent", now.Add(-time.Minute), time.Hour, false},
		{"old", now.Add(-2 * time.Hour), time.Hour, true},
		{"disabled, never done", time.Time{}, 0, false},
		{"disabled, old", now.Add(-48 * time.Hour), 0, false},
	}
	for _, c := range cases {
		if got := FullDue(c.last, c.interval, now); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestPlanForFullDue(t *testing.T) {
	for _, c := range []struct{ sTok, sCTag, rTok, rCTag string }{
		{"t1", "c1", "t1", "c1"}, // would be skip
		{"t1", "c1", "t2", "c1"}, // would be sync
		{"", "c1", "", "c1"},     // would be skip (ctag)
	} {
		if got := PlanFor(c.sTok, c.sCTag, c.rTok, c.rCTag, true); got != PlanFull {
			t.Errorf("%+v: got %v want PlanFull", c, got)
		}
	}
}

func TestPlanFor(t *testing.T) {
	cases := []struct {
		name                     string
		sTok, sCTag, rTok, rCTag string
		want                     Plan
	}{
		{"first sync with token support", "", "", "t1", "c1", PlanFull},
		{"first sync without token", "", "", "", "c1", PlanFull},
		{"token unchanged", "t1", "c1", "t1", "c2", PlanSkip},
		{"token changed", "t1", "c1", "t2", "c1", PlanSync},
		{"no token support, ctag same", "", "c1", "", "c1", PlanSkip},
		{"no token support, ctag changed", "", "c1", "", "c2", PlanFull},
		{"no token, no ctag", "", "", "", "", PlanFull},
		{"server dropped token support", "t1", "c1", "", "c1", PlanSkip},
		{"server dropped token support, ctag changed", "t1", "c1", "", "c2", PlanFull},
	}
	for _, c := range cases {
		if got := PlanFor(c.sTok, c.sCTag, c.rTok, c.rCTag, false); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestGuardDeletions(t *testing.T) {
	cases := []struct {
		name                         string
		full                         bool
		listed, active, del, pct, mn int
		blocked                      bool
	}{
		{"nothing to delete", true, 0, 0, 0, 50, 10, false},
		{"empty listing with archive items", true, 0, 3, 3, 50, 10, true},
		{"empty sync report is fine", false, 0, 3, 3, 50, 10, false},
		{"small deletion", true, 95, 100, 5, 50, 10, false},
		{"over pct but under min", true, 2, 10, 8, 50, 10, false},
		{"over pct and over min", true, 40, 100, 60, 50, 10, true},
		{"exactly pct", true, 50, 100, 50, 50, 10, false},
		{"incremental mass delete", false, 0, 100, 60, 50, 10, true},
		{"lower pct", true, 70, 100, 30, 20, 10, true},
	}
	for _, c := range cases {
		err := GuardDeletions(c.full, c.listed, c.active, c.del, c.pct, c.mn)
		if (err != nil) != c.blocked {
			t.Errorf("%s: blocked=%v want %v (%v)", c.name, err != nil, c.blocked, err)
		}
	}
}
