// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if c.SyncInterval != time.Hour || c.SyncConcurrency != 4 || c.ExportConcurrency != 2 || c.DeleteGuardPercent != 50 ||
		c.DeleteGuardMin != 10 || c.DAVMaxResponseBytes != 50<<20 || c.DAVMaxResourceBytes != 10<<20 {
		t.Fatalf("unexpected sync defaults: %+v", c)
	}
}

func TestWebSettings(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.SessionIdleTimeout != 2*time.Hour || c.SessionMaxAge != 24*time.Hour ||
		c.InstanceName != "caldav-carddav-archiver" || c.CookieSecure != "auto" || c.SecureCookies() {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for _, tc := range []struct {
		base, mode string
		want       bool
	}{{"https://a.example", "", true}, {"http://a.example", "", false}, {"http://a.example", "true", true}, {"https://a.example", "false", false}} {
		c, err := Load(env(map[string]string{"ARCHIVER_BASE_URL": tc.base, "ARCHIVER_COOKIE_SECURE": tc.mode}))
		if err != nil || c.SecureCookies() != tc.want {
			t.Errorf("%+v: got %v %v", tc, c.SecureCookies(), err)
		}
	}
	c, err = Load(env(map[string]string{"ARCHIVER_SESSION_IDLE_TIMEOUT": "48h", "ARCHIVER_SESSION_MAX_AGE": "12h", "ARCHIVER_INSTANCE_NAME": " Archive "}))
	if err != nil || c.SessionIdleTimeout != 12*time.Hour || c.InstanceName != "Archive" {
		t.Fatalf("idle capped to max age: %+v %v", c, err)
	}
}

func TestFullResyncInterval(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.FullResyncInterval != 24*time.Hour {
		t.Fatalf("default: %v %v", c, err)
	}
	for v, want := range map[string]time.Duration{"0": 0, "6h": 6 * time.Hour} {
		c, err := Load(env(map[string]string{"ARCHIVER_FULL_RESYNC_INTERVAL": v}))
		if err != nil || c.FullResyncInterval != want {
			t.Errorf("%s: got %v, %v", v, c.FullResyncInterval, err)
		}
	}
	for _, v := range []string{"-1h", "daily"} {
		if _, err := Load(env(map[string]string{"ARCHIVER_FULL_RESYNC_INTERVAL": v})); err == nil {
			t.Errorf("%s: expected error", v)
		}
	}
}

func TestSyncValues(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	c, err := Load(env(map[string]string{
		"ARCHIVER_SYNC_INTERVAL":        "30m",
		"ARCHIVER_SYNC_CONCURRENCY":     "2",
		"ARCHIVER_EXPORT_CONCURRENCY":   "5",
		"ARCHIVER_DELETE_GUARD_PERCENT": "20",
		"ARCHIVER_MASTER_KEY_OLD":       key,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.SyncInterval != 30*time.Minute || c.SyncConcurrency != 2 || c.ExportConcurrency != 5 || c.DeleteGuardPercent != 20 || len(c.MasterKeyOld) != 32 {
		t.Fatalf("unexpected: %+v", c)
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
		"short interval": {"ARCHIVER_SYNC_INTERVAL": "10s"},
		"bad interval":   {"ARCHIVER_SYNC_INTERVAL": "hourly"},
		"zero workers":   {"ARCHIVER_SYNC_CONCURRENCY": "0"},
		"guard > 100":    {"ARCHIVER_DELETE_GUARD_PERCENT": "101"},
		"bad old key":    {"ARCHIVER_MASTER_KEY_OLD": "!!!"},
		"cookie secure":  {"ARCHIVER_COOKIE_SECURE": "maybe"},
		"short idle":     {"ARCHIVER_SESSION_IDLE_TIMEOUT": "1m"},
		"bad max age":    {"ARCHIVER_SESSION_MAX_AGE": "forever"},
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
