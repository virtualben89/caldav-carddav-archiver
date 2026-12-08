// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzSearchQuery: the plain-word classifier must never let tsquery syntax
// through (the prefix query is built from its words only), and the trigram
// terms respect their bounds.
func FuzzSearchQuery(f *testing.F) {
	for _, s := range []string{"team besprech", "\"phrase\" OR x -y", "a & b | !c", "x:* y", "ŉ müller", "OR", "  ", "a\tb\nc",
		strings.Repeat("wörd ", 100)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if p := prefixQuery(text); p != "" {
			if !strings.HasSuffix(p, ":*") {
				t.Fatalf("%q -> %q", text, p)
			}
			for _, w := range strings.Split(strings.TrimSuffix(p, ":*"), " & ") {
				if w == "" || w == "OR" || strings.IndexFunc(w, func(r rune) bool { return !isWordRune(r) }) >= 0 {
					t.Fatalf("%q -> unsafe term %q", text, w)
				}
			}
		}
		terms := trgmTerms(text)
		if len(terms) > maxTrgmTerms {
			t.Fatalf("%d terms", len(terms))
		}
		for _, w := range terms {
			if utf8.RuneCountInString(w) < 3 {
				t.Fatalf("short term %q", w)
			}
		}
	})
}
