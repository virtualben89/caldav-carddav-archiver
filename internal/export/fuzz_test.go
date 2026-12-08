// SPDX-License-Identifier: AGPL-3.0-only

package export

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// FuzzSafeName: whatever a UID or href contains, the result is one harmless
// path segment (also used for restore resource names), and the allocator
// never hands out a name twice.
func FuzzSafeName(f *testing.F) {
	for _, s := range []string{"../../etc/passwd", "a/b\\c", "..", " . ", "CON.ics", "evil\u202egnp.ics", "\x00\x01",
		strings.Repeat("ä", 100), "ok-name_1@x.(y)+z", "\xff\xfe", "x.", "COM1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n := SafeName(s)
		if n == "" || len(n) > maxNameBytes+1 || !utf8.ValidString(n) {
			t.Fatalf("%q -> %q", s, n)
		}
		if n == "." || n == ".." || strings.HasPrefix(n, ".") || strings.HasPrefix(n, " ") ||
			strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") {
			t.Fatalf("%q -> %q (dots/spaces)", s, n)
		}
		for _, r := range n {
			if r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
				t.Fatalf("%q -> %q contains %U", s, n, r)
			}
		}
		used := names{}
		a, b := used.Unique(n, ".ics"), used.Unique(strings.ToUpper(n), ".ics")
		if strings.EqualFold(a, b) {
			t.Fatalf("duplicate %q %q", a, b)
		}
	})
}
