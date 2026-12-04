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
	"net/netip"
	"net/url"
	"os"
	"strings"
)

// Config holds all runtime settings.
type Config struct {
	ListenAddr     string
	DatabaseURL    string // secret
	MasterKey      []byte // secret, nil when unset
	LogLevel       slog.Level
	TrustedProxies []netip.Prefix
	BaseURL        string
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

	if mk := get("ARCHIVER_MASTER_KEY"); mk != "" {
		key, err := base64.StdEncoding.DecodeString(mk)
		switch {
		case err != nil:
			errs = append(errs, errors.New("ARCHIVER_MASTER_KEY: not valid base64"))
		case len(key) != 32:
			errs = append(errs, fmt.Errorf("ARCHIVER_MASTER_KEY: must decode to 32 bytes, got %d", len(key)))
		default:
			c.MasterKey = key
		}
	}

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
