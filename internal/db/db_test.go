// SPDX-License-Identifier: AGPL-3.0-only

package db

import "testing"

func TestPoolSize(t *testing.T) {
	for in, want := range map[int]int32{0: 10, 1: 10, 3: 10, 4: 12, 64: 132} {
		if got := PoolSize(in); got != want {
			t.Errorf("PoolSize(%d)=%d want %d", in, got, want)
		}
	}
}
