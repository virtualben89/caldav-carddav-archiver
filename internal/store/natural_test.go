// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"slices"
	"testing"
)

func TestNaturalCmp(t *testing.T) {
	got := []string{"s10", "S2", "s1", "beta", "Alpha", "s9"}
	slices.SortStableFunc(got, naturalCmp)
	want := []string{"Alpha", "beta", "s1", "S2", "s9", "s10"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}
