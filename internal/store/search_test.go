// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"strings"
	"testing"
)

func TestPrefixQuery(t *testing.T) {
	for in, want := range map[string]string{
		"Besprech":          "Besprech:*",
		"team  Besprech":    "team & Besprech:*",
		"Renée 2026":        "Renée & 2026:*",
		`"exact phrase"`:    "",
		"a -b":              "",
		"a OR b":            "",
		"x:* & y":           "",
		"a|b":               "",
		"foo'bar":           "",
		"":                  "",
		"   ":               "",
		"drop table!":       "",
		"Straße Köln":       "Straße & Köln:*",
		"(a)":               "",
		"user@example.com":  "",
		"\u0301combining":   "", // combining mark is not a letter
		"日本":                "日本:*",
		"x\\":               "",
		"x' OR '1'='1":      "",
		"select & from":     "",
		"ok\u202eoverride":  "",
		"tab\tseparated ok": "tab & separated & ok:*",
	} {
		if got := prefixQuery(in); got != want {
			t.Errorf("prefixQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTrgmTerms(t *testing.T) {
	for in, want := range map[string]string{
		"Besprechung":  "Besprechung",
		"ab Mei":       "Mei",
		"Café  Müller": "Café,Müller",
		"ab cd":        "",
	} {
		if got := strings.Join(trgmTerms(in), ","); got != want {
			t.Errorf("trgmTerms(%q) = %q, want %q", in, got, want)
		}
	}
	if n := len(trgmTerms(strings.Repeat("word ", 50))); n != maxTrgmTerms {
		t.Fatal(n)
	}
}

func TestBuildSearchParameterized(t *testing.T) {
	evil := `'); DROP TABLE items; --`
	for _, mode := range []string{ModeFTS, ModeTrgm} {
		for _, all := range []bool{false, true} {
			cte, snippet, _, args := buildSearch(Viewer{UserID: 7}, SearchQuery{Text: evil + " abc", AllVersions: all, Kind: "event", AccountID: 3}, mode)
			if strings.Contains(cte+snippet, "DROP") {
				t.Fatalf("%s: user input in SQL text", mode)
			}
			if args[0] != false || args[1] != int64(7) {
				t.Fatal("viewer args not first")
			}
			if all != strings.Contains(cte, "DISTINCT ON") {
				t.Fatal("all-versions scope")
			}
		}
	}
}
