// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"crypto/sha256"
	"testing"
)

func TestDecide(t *testing.T) {
	a := sha256.Sum256([]byte("a"))
	b := sha256.Sum256([]byte("b"))
	cases := []struct {
		name     string
		existing *ItemState
		sum      []byte
		want     Outcome
		write    bool
	}{
		{"new item", nil, a[:], OutcomeNew, true},
		{"item without version", &ItemState{}, a[:], OutcomeNew, true},
		{"unchanged", &ItemState{SHA256: a[:]}, a[:], OutcomeUnchanged, false},
		{"changed", &ItemState{SHA256: a[:]}, b[:], OutcomeChanged, true},
		{"reappeared unchanged", &ItemState{SHA256: a[:], Deleted: true}, a[:], OutcomeUnchanged, false},
		{"reappeared changed", &ItemState{SHA256: a[:], Deleted: true}, b[:], OutcomeChanged, true},
	}
	for _, c := range cases {
		got, write := Decide(c.existing, c.sum)
		if got != c.want || write != c.write {
			t.Errorf("%s: got %v/%v want %v/%v", c.name, got, write, c.want, c.write)
		}
	}
}
