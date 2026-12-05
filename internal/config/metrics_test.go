// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsSettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.Metrics || c.MetricsAccountLabels != "id" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	tokFile := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tokFile, []byte("file-token-0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ok := range []map[string]string{
		{"ARCHIVER_METRICS": "on", "ARCHIVER_METRICS_TOKEN": "0123456789abcdef"},
		{"ARCHIVER_METRICS": "on", "ARCHIVER_METRICS_ADDR": "127.0.0.1:9090", "ARCHIVER_METRICS_ACCOUNT_LABELS": "email"},
		{"ARCHIVER_METRICS": "on", "ARCHIVER_METRICS_TOKEN_FILE": tokFile},
		{"ARCHIVER_METRICS": "off"},
	} {
		c, err := Load(env(ok))
		if err != nil {
			t.Errorf("%v: %v", ok, err)
		}
		if ok["ARCHIVER_METRICS_TOKEN_FILE"] != "" && c.MetricsToken != "file-token-0123456789" {
			t.Errorf("token file not read: %q", c.MetricsToken)
		}
	}
	for _, bad := range []map[string]string{
		{"ARCHIVER_METRICS": "on"}, // unprotected on the main listener
		{"ARCHIVER_METRICS": "maybe"},
		{"ARCHIVER_METRICS": "on", "ARCHIVER_METRICS_TOKEN": "short-tok"},
		{"ARCHIVER_METRICS": "on", "ARCHIVER_METRICS_ADDR": "9090"},
		{"ARCHIVER_METRICS_ACCOUNT_LABELS": "name"},
	} {
		if _, err := Load(env(bad)); err == nil {
			t.Errorf("accepted %v", bad)
		} else if strings.Contains(err.Error(), "short-tok") {
			t.Errorf("error leaks the token: %v", err)
		}
	}
}
