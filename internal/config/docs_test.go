// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// TestEnvDocs keeps the configuration reference in README.md and
// README.de.md in sync with the variables Load reads: every ARCHIVER_*
// name in config.go must have a table row in both READMEs, and every row
// must name a variable that exists.
func TestEnvDocs(t *testing.T) {
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, m := range regexp.MustCompile(`"(ARCHIVER_[A-Z0-9_]+)"`).FindAllStringSubmatch(string(src), -1) {
		if !slices.Contains(code, m[1]) {
			code = append(code, m[1])
		}
	}
	slices.Sort(code)
	if len(code) < 20 {
		t.Fatalf("only %d variables found in config.go", len(code))
	}
	row := regexp.MustCompile("(?m)^\\| `(ARCHIVER_[A-Z0-9_]+)` \\|")
	for _, doc := range []string{"../../README.md", "../../README.de.md"} {
		b, err := os.ReadFile(doc) //nolint:gosec // fixed README paths
		if err != nil {
			t.Fatal(err)
		}
		var documented []string
		for _, m := range row.FindAllStringSubmatch(string(b), -1) {
			documented = append(documented, m[1])
		}
		slices.Sort(documented)
		for _, v := range code {
			if !slices.Contains(documented, v) {
				t.Errorf("%s: %s is read by config.Load but has no table row", doc, v)
			}
		}
		for _, v := range documented {
			if !slices.Contains(code, v) {
				t.Errorf("%s: documents %s, which config.Load does not read", doc, v)
			}
		}
		if len(slices.Compact(slices.Clone(documented))) != len(documented) {
			t.Errorf("%s: duplicate rows", doc)
		}
	}
}
