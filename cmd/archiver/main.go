// SPDX-License-Identifier: AGPL-3.0-only

// Command archiver is the CalDAV/CardDAV archive server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/config"
	"github.com/virtualben89/caldav-carddav-archiver/internal/web"
)

// version is injected via -ldflags "-X main.version=...".
var version = "dev"

const usage = "usage: archiver <serve|healthcheck|version>"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "healthcheck":
		err = healthcheck()
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func serve() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	opts := web.Options{
		Addr:           cfg.ListenAddr,
		Logger:         logger,
		Version:        version,
		TrustedProxies: cfg.TrustedProxies,
	}
	if cfg.DatabaseURL != "" {
		opts.Ready = tcpReady(cfg.DatabaseURL)
	}
	srv, err := web.New(opts)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx)
}

// tcpReady checks that the database host accepts TCP connections.
// shortcut: no SQL ping until a Postgres driver is added in M1; replace then.
func tcpReady(dbURL string) func(context.Context) error {
	return func(ctx context.Context) error {
		u, err := url.Parse(dbURL)
		if err != nil {
			return errors.New("invalid database URL")
		}
		port := u.Port()
		if port == "" {
			port = "5432"
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
		if err != nil {
			return err // net errors do not include credentials
		}
		return conn.Close()
	}
}

func healthcheck() error {
	addr := os.Getenv("ARCHIVER_LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", nil) //nolint:gosec // loopback only, port from own config
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // fixed loopback URL
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %d", resp.StatusCode)
	}
	return nil
}
