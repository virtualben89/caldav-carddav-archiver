// SPDX-License-Identifier: AGPL-3.0-only

package i18n

import "testing"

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
