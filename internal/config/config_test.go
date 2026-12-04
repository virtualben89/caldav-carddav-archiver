// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8080" || c.MasterKey != nil || c.LogLevel != slog.LevelInfo {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestValues(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	c, err := Load(env(map[string]string{
		"ARCHIVER_LISTEN_ADDR":     "127.0.0.1:9000",
		"ARCHIVER_MASTER_KEY":      key,
		"ARCHIVER_LOG_LEVEL":       "debug",
		"ARCHIVER_TRUSTED_PROXIES": "10.0.0.0/8, 192.168.1.5/32",
		"ARCHIVER_BASE_URL":        "https://x.example/",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.MasterKey) != 32 || c.LogLevel != slog.LevelDebug || len(c.TrustedProxies) != 2 || c.BaseURL != "https://x.example" {
		t.Fatalf("unexpected: %+v", c)
	}
}

func TestInvalid(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	for name, m := range map[string]map[string]string{
		"key not base64": {"ARCHIVER_MASTER_KEY": "!!!"},
		"key too short":  {"ARCHIVER_MASTER_KEY": short},
		"bad level":      {"ARCHIVER_LOG_LEVEL": "loud"},
		"bad cidr":       {"ARCHIVER_TRUSTED_PROXIES": "nope"},
		"bad url":        {"ARCHIVER_BASE_URL": "ftp://x"},
	} {
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestFileVariant(t *testing.T) {
	f := filepath.Join(t.TempDir(), "db")
	if err := os.WriteFile(f, []byte("postgres://secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(env(map[string]string{"ARCHIVER_DATABASE_URL_FILE": f}))
	if err != nil || c.DatabaseURL != "postgres://secret" {
		t.Fatalf("got %q, %v", c.DatabaseURL, err)
	}
	_, err = Load(env(map[string]string{"ARCHIVER_DATABASE_URL_FILE": f, "ARCHIVER_DATABASE_URL": "x"}))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected conflict error without secret, got %v", err)
	}
	if _, err = Load(env(map[string]string{"ARCHIVER_DATABASE_URL_FILE": f + ".missing"})); err == nil {
		t.Fatal("expected error for missing file")
	}
}
