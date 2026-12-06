// SPDX-License-Identifier: AGPL-3.0-only

// Package config loads the runtime configuration from environment variables.
// Every variable NAME may also be provided as NAME_FILE pointing to a file
// whose trimmed content is the value (Docker secrets).
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // zone database for distroless images without /usr/share/zoneinfo
)

// Config holds all runtime settings.
type Config struct {
	ListenAddr     string
	DatabaseURL    string // secret
	MasterKey      []byte // secret, nil when unset
	LogLevel       slog.Level
	TrustedProxies []netip.Prefix
	BaseURL        string

	MasterKeyOld []byte // secret, only used by rotate-key

	SyncInterval    time.Duration // default interval between account syncs
	SyncConcurrency int           // max accounts synced in parallel

	ExportConcurrency int // max ZIP exports running at the same time

	RestoreConcurrency int    // parallel PUTs per restore job
	RestorePrefix      string // prefix of restored collection names

	FullResyncInterval time.Duration // full reconciliation per collection, 0 disables

	// Archive safety guard: a sync never deletes more than DeleteGuardPercent
	// of a collection's items when that is also more than DeleteGuardMin items.
	DeleteGuardPercent int
	DeleteGuardMin     int

	DAVMaxResponseBytes int64
	DAVMaxResourceBytes int64

	// Web UI
	CookieSecure       string         // auto, true or false
	SessionIdleTimeout time.Duration  // default 2h
	SessionMaxAge      time.Duration  // absolute session lifetime, default 24h
	InstanceName       string         // UI title and TOTP issuer
	Location           *time.Location // UI timezone (ARCHIVER_TIMEZONE), default UTC

	// Prometheus /metrics (off by default). Enabled requires a bearer token
	// or a separate listen address.
	Metrics              bool
	MetricsToken         string // secret
	MetricsAddr          string // "" = served on ListenAddr
	MetricsAccountLabels string // id or email
}

// SecureCookies resolves CookieSecure: auto means "BaseURL is https".
func (c *Config) SecureCookies() bool {
	switch c.CookieSecure {
	case "true":
		return true
	case "false":
		return false
	}
	return strings.HasPrefix(c.BaseURL, "https://")
}

// Load reads the configuration using getenv (os.Getenv in production).
func Load(getenv func(string) string) (*Config, error) {
	c := &Config{}
	var errs []error
	get := func(name string) string {
		v, err := value(getenv, name)
		if err != nil {
			errs = append(errs, err)
		}
		return v
	}

	c.ListenAddr = get("ARCHIVER_LISTEN_ADDR")
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	c.DatabaseURL = get("ARCHIVER_DATABASE_URL")

	masterKey := func(name string) []byte {
		mk := get(name)
		if mk == "" {
			return nil
		}
		key, err := base64.StdEncoding.DecodeString(mk)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: not valid base64", name))
		case len(key) != 32:
			errs = append(errs, fmt.Errorf("%s: must decode to 32 bytes, got %d", name, len(key)))
		default:
			return key
		}
		return nil
	}
	c.MasterKey = masterKey("ARCHIVER_MASTER_KEY")
	c.MasterKeyOld = masterKey("ARCHIVER_MASTER_KEY_OLD")

	c.SyncInterval = time.Hour
	if v := get("ARCHIVER_SYNC_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			errs = append(errs, errors.New("ARCHIVER_SYNC_INTERVAL: must be a Go duration >= 1m"))
		}
		c.SyncInterval = d
	}
	c.FullResyncInterval = 24 * time.Hour
	if v := get("ARCHIVER_FULL_RESYNC_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			errs = append(errs, errors.New("ARCHIVER_FULL_RESYNC_INTERVAL: must be a Go duration >= 0 (0 disables)"))
		}
		c.FullResyncInterval = d
	}
	posInt := func(name string, def, upper int) int {
		v := get(name)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > upper {
			errs = append(errs, fmt.Errorf("%s: must be an integer between 1 and %d", name, upper))
		}
		return n
	}
	c.SyncConcurrency = posInt("ARCHIVER_SYNC_CONCURRENCY", 4, 64)
	c.ExportConcurrency = posInt("ARCHIVER_EXPORT_CONCURRENCY", 2, 64)
	c.RestoreConcurrency = posInt("ARCHIVER_RESTORE_CONCURRENCY", 2, 16)
	c.RestorePrefix = "Restored-"
	if v := get("ARCHIVER_RESTORE_PREFIX"); v != "" {
		c.RestorePrefix = v
		if len(v) > 40 || strings.ContainsAny(v, "\r\n\t") {
			errs = append(errs, errors.New("ARCHIVER_RESTORE_PREFIX: at most 40 characters, no control characters"))
		}
	}
	c.DeleteGuardPercent = posInt("ARCHIVER_DELETE_GUARD_PERCENT", 50, 100)
	c.DeleteGuardMin = posInt("ARCHIVER_DELETE_GUARD_MIN", 10, 1_000_000)
	c.DAVMaxResponseBytes = int64(posInt("ARCHIVER_DAV_MAX_RESPONSE_MIB", 50, 4096)) << 20
	c.DAVMaxResourceBytes = int64(posInt("ARCHIVER_DAV_MAX_RESOURCE_MIB", 10, 1024)) << 20

	if ll := get("ARCHIVER_LOG_LEVEL"); ll != "" {
		if err := c.LogLevel.UnmarshalText([]byte(ll)); err != nil {
			errs = append(errs, fmt.Errorf("ARCHIVER_LOG_LEVEL: %w", err))
		}
	}

	for _, p := range strings.Split(get("ARCHIVER_TRUSTED_PROXIES"), ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("ARCHIVER_TRUSTED_PROXIES: %w", err))
			continue
		}
		c.TrustedProxies = append(c.TrustedProxies, pfx.Masked())
	}

	c.BaseURL = strings.TrimRight(get("ARCHIVER_BASE_URL"), "/")
	if c.BaseURL != "" {
		u, err := url.Parse(c.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, errors.New("ARCHIVER_BASE_URL: must be an absolute http(s) URL"))
		}
	}

	c.CookieSecure = strings.ToLower(get("ARCHIVER_COOKIE_SECURE"))
	switch c.CookieSecure {
	case "":
		c.CookieSecure = "auto"
	case "auto", "true", "false":
	default:
		errs = append(errs, errors.New("ARCHIVER_COOKIE_SECURE: must be auto, true or false"))
	}
	dur := func(name string, def, lo time.Duration) time.Duration {
		v := get(name)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < lo {
			errs = append(errs, fmt.Errorf("%s: must be a Go duration >= %s", name, lo))
		}
		return d
	}
	c.SessionIdleTimeout = dur("ARCHIVER_SESSION_IDLE_TIMEOUT", 2*time.Hour, 5*time.Minute)
	c.SessionMaxAge = dur("ARCHIVER_SESSION_MAX_AGE", 24*time.Hour, 5*time.Minute)
	if c.SessionIdleTimeout > c.SessionMaxAge {
		c.SessionIdleTimeout = c.SessionMaxAge
	}
	c.InstanceName = strings.TrimSpace(get("ARCHIVER_INSTANCE_NAME"))
	if c.InstanceName == "" {
		c.InstanceName = "caldav-carddav-archiver"
	}
	if len(c.InstanceName) > 64 {
		errs = append(errs, errors.New("ARCHIVER_INSTANCE_NAME: at most 64 characters"))
	}

	c.Location = time.UTC
	if v := strings.TrimSpace(get("ARCHIVER_TIMEZONE")); v != "" {
		loc, err := time.LoadLocation(v)
		if err != nil || v == "Local" {
			errs = append(errs, errors.New("ARCHIVER_TIMEZONE: must be an IANA zone name such as Europe/Berlin"))
		} else {
			c.Location = loc
		}
	}

	switch m := strings.ToLower(get("ARCHIVER_METRICS")); m {
	case "", "off", "false":
	case "on", "true":
		c.Metrics = true
	default:
		errs = append(errs, errors.New("ARCHIVER_METRICS: must be on or off"))
	}
	c.MetricsToken = get("ARCHIVER_METRICS_TOKEN")
	c.MetricsAddr = get("ARCHIVER_METRICS_ADDR")
	c.MetricsAccountLabels = strings.ToLower(get("ARCHIVER_METRICS_ACCOUNT_LABELS"))
	switch c.MetricsAccountLabels {
	case "":
		c.MetricsAccountLabels = "id"
	case "id", "email":
	default:
		errs = append(errs, errors.New("ARCHIVER_METRICS_ACCOUNT_LABELS: must be id or email"))
	}
	if c.MetricsToken != "" && len(c.MetricsToken) < 16 {
		errs = append(errs, errors.New("ARCHIVER_METRICS_TOKEN: at least 16 characters"))
	}
	if c.Metrics && c.MetricsToken == "" && c.MetricsAddr == "" {
		errs = append(errs, errors.New("ARCHIVER_METRICS=on needs ARCHIVER_METRICS_TOKEN or a separate ARCHIVER_METRICS_ADDR"))
	}
	if c.MetricsAddr != "" {
		if _, _, err := net.SplitHostPort(c.MetricsAddr); err != nil {
			errs = append(errs, errors.New("ARCHIVER_METRICS_ADDR: must be host:port, e.g. 127.0.0.1:9090"))
		}
	}

	return c, errors.Join(errs...)
}

// value returns NAME, or the content of the file named by NAME_FILE.
// Setting both is an error. Error messages never contain secret values.
func value(getenv func(string) string, name string) (string, error) {
	v, file := getenv(name), getenv(name+"_FILE")
	if file == "" {
		return v, nil
	}
	if v != "" {
		return "", fmt.Errorf("%s and %s_FILE are both set", name, name)
	}
	b, err := os.ReadFile(file) //nolint:gosec // path is operator-provided configuration
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}
