// SPDX-License-Identifier: AGPL-3.0-only

package i18n

import (
	"fmt"
	"strings"
	"testing"
)

func TestCatalogsHaveIdenticalKeys(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range Languages {
		for k := range c[Default] {
			if _, ok := c[l][k]; !ok {
				t.Errorf("%s missing key %q", l, k)
			}
		}
		for k := range c[l] {
			if _, ok := c[Default][k]; !ok {
				t.Errorf("%s has extra key %q", l, k)
			}
		}
	}
}

// Every plural key needs both forms, and the base key must not linger.
func TestPluralKeysComplete(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range Languages {
		for k := range c[l] {
			if base, ok := strings.CutSuffix(k, ".one"); ok {
				if _, ok := c[l][base+".other"]; !ok {
					t.Errorf("%s: %q has no .other", l, base)
				}
				if _, ok := c[l][base]; ok {
					t.Errorf("%s: %q exists next to its plural forms", l, base)
				}
			}
			// "kind.other" style keys exist too; only counted messages are plural forms.
			if base, ok := strings.CutSuffix(k, ".other"); ok && strings.Contains(c[l][k], "%d") {
				if _, ok := c[l][base+".one"]; !ok {
					t.Errorf("%s: %q has no .one", l, base)
				}
			}
		}
	}
}

func TestPlural(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		lang string
		n    int
		want string
	}{
		{"de", 1, "Dieser Server kann nicht gelöscht werden, solange 1 Konto ihn verwendet."},
		{"de", 3, "Dieser Server kann nicht gelöscht werden, solange 3 Konten ihn verwenden."},
		{"en", 1, "This server cannot be deleted while 1 account uses it."},
		{"en", 0, "This server cannot be deleted while 0 accounts use it."},
	} {
		if got := fmt.Sprintf(c.T(tc.lang, Plural("srv.delete_blocked", tc.n)), tc.n); got != tc.want {
			t.Errorf("%s %d: %q", tc.lang, tc.n, got)
		}
	}
}

func TestMatch(t *testing.T) {
	for in, want := range map[string]string{
		"":                        "en",
		"de":                      "de",
		"de-DE,de;q=0.9,en;q=0.8": "de",
		"en-US,en;q=0.9,de;q=0.8": "en",
		"fr,de;q=0.5":             "de",
		"fr":                      "en",
		"de;q=0":                  "en",
		"en;q=0.3,de;q=0.7":       "de",
	} {
		if got := Match(in); got != want {
			t.Errorf("Match(%q)=%q want %q", in, got, want)
		}
	}
}

func TestT(t *testing.T) {
	c := Catalog{"en": {"a": "A"}, "de": {}}
	if c.T("de", "a") != "A" || c.T("de", "zz") != "zz" {
		t.Fatal("fallback broken")
	}
}
