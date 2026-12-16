// SPDX-License-Identifier: AGPL-3.0-only

//go:build race

package extract

// The race detector slows the parser down 5-10x; see slowLimit in fuzz_test.go.
const raceEnabled = true
