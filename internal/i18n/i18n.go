// SPDX-License-Identifier: AGPL-3.0-only

// Package i18n is a tiny catalog-based translation helper (en, de).
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

//go:embed locales/*.json
var files embed.FS

// Default is the fallback language.
const Default = "en"

// Languages lists the supported language tags.
var Languages = []string{"en", "de"}

// Catalog maps language -> key -> message.
type Catalog map[string]map[string]string

// Load parses the embedded catalogs.
func Load() (Catalog, error) {
	c := Catalog{}
	for _, l := range Languages {
		b, err := files.ReadFile("locales/" + l + ".json")
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("locales/%s.json: %w", l, err)
		}
		c[l] = m
	}
	return c, nil
}

// T returns the message for key in lang, falling back to Default, then to the key itself.
func (c Catalog) T(lang, key string) string {
	if s, ok := c[lang][key]; ok {
		return s
	}
	if s, ok := c[Default][key]; ok {
		return s
	}
	return key
}

// Plural returns key+".one" for n == 1 and key+".other" otherwise (the rule of
// both en and de). Add a language with other rules here.
func Plural(key string, n int) string {
	if n == 1 {
		return key + ".one"
	}
	return key + ".other"
}

// Match picks the best supported language from an Accept-Language header.
func Match(header string) string {
	type cand struct {
		lang string
		q    float64
	}
	best := cand{Default, -1}
	for _, part := range strings.Split(header, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		if p := strings.TrimSpace(params); strings.HasPrefix(p, "q=") {
			if v, err := strconv.ParseFloat(p[2:], 64); err == nil {
				q = v
			}
		}
		base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		if q <= 0 || q <= best.q {
			continue
		}
		for _, l := range Languages {
			if base == l {
				best = cand{l, q}
			}
		}
	}
	return best.lang
}
