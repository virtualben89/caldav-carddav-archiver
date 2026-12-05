// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"testing"
	"time"
)

func TestNextDueJitter(t *testing.T) {
	last := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	offsets := map[time.Duration]bool{}
	for id := int64(1); id <= 50; id++ {
		due := NextDue(id, &last, time.Hour, 0)
		if due.Before(last.Add(30*time.Minute)) || !due.Before(last.Add(90*time.Minute)) {
			t.Fatalf("id %d: due %v outside [last+30m, last+90m)", id, due)
		}
		if due != NextDue(id, &last, time.Hour, 0) {
			t.Fatal("not deterministic")
		}
		// The slot (offset within the hour) is stable across later syncs.
		later := due.Add(3 * time.Minute)
		if next := NextDue(id, &later, time.Hour, 0); next.Sub(due) != time.Hour {
			t.Fatalf("id %d: slot moved: %v -> %v", id, due, next)
		}
		offsets[due.Sub(due.Truncate(time.Hour))] = true
	}
	if len(offsets) < 40 {
		t.Fatalf("accounts not spread: %d distinct offsets of 50", len(offsets))
	}
	if !NextDue(1, nil, time.Hour, 0).IsZero() {
		t.Fatal("never synced must be due immediately")
	}
}

func TestNextDueBackoff(t *testing.T) {
	last := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for failures, want := range map[int]time.Duration{1: time.Hour, 2: 2 * time.Hour, 3: 4 * time.Hour, 5: 16 * time.Hour,
		6: 24 * time.Hour, 50: 24 * time.Hour} {
		if got := NextDue(7, &last, time.Hour, failures).Sub(last); got != want {
			t.Errorf("%d failures: %v, want %v", failures, got, want)
		}
	}
	// An interval longer than the cap is never shortened.
	if got := NextDue(7, &last, 48*time.Hour, 3).Sub(last); got != 48*time.Hour {
		t.Fatalf("long interval: %v", got)
	}
	x := SchedState{ID: 7, Last: &last, Failures: 2}
	if x.Due(30*time.Minute).Sub(last) != time.Hour {
		t.Fatal("default interval not used")
	}
}
