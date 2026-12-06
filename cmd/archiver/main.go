// SPDX-License-Identifier: AGPL-3.0-only

// Command archiver is the CalDAV/CardDAV archive server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/jobs"
	"github.com/virtualben89/caldav-carddav-archiver/internal/notify"
	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/web"
)

// version is injected via -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: archiver <command> [flags]

commands:
  serve                       run web server and sync scheduler
  migrate                     apply database migrations
  server add|list|set-api-key|set-service-account
                              manage source DAV servers and provider credentials
  provider list-accounts|import
                              list a Mailcow/Stalwart server's accounts and import them
  account add|list|enable|disable|test|purge
                              manage archived accounts (purge: delete an account's archive)
  account restore-credential set|test|clear --id N
                              manage an account's restore (write) credential
  sync --account ID | --all   sync now and print a summary
  export --account ID [--collection ID] [--at RFC3339] [--include-deleted] --out FILE|-
                              write an account or collection as ZIP
  restore --collection ID | --items ID,ID | --version ID [flags]
                              restore archived data into a new collection on the server
  restore status|cancel --job N
                              show or cancel a restore job
  user create-admin|list|reset-password|reset-2fa|disable|enable
                              manage web UI users (bootstrap and recovery)
  rotate-key                  re-encrypt secrets from ARCHIVER_MASTER_KEY_OLD to ARCHIVER_MASTER_KEY
  healthcheck                 probe the local /healthz (for Docker)
  version                     print the version

Run "archiver <command> --help" for command flags.`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1], os.Args[2:])
	stop()
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(0)
	case errors.Is(err, errUsage):
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func run(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "serve":
		return serve(ctx)
	case "healthcheck":
		return healthcheck()
	case "version":
		fmt.Println(version)
		return nil
	case "migrate":
		return cmdMigrate(ctx, args)
	case "server":
		return cmdServer(ctx, args)
	case "account":
		return cmdAccount(ctx, args)
	case "provider":
		return cmdProvider(ctx, args)
	case "sync":
		return cmdSync(ctx, args)
	case "export":
		return cmdExport(ctx, args)
	case "restore":
		return cmdRestore(ctx, args)
	case "rotate-key":
		return cmdRotateKey(ctx, args)
	case "user":
		return cmdUser(ctx, args)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	}
	return errUsage
}

func serve(ctx context.Context) error {
	a, err := setup(ctx, false, true)
	if err != nil {
		return err
	}
	defer a.close()

	opts := web.Options{
		Addr:           a.cfg.ListenAddr,
		Logger:         a.log,
		Version:        version,
		TrustedProxies: a.cfg.TrustedProxies,
		BaseURL:        a.cfg.BaseURL,
		CookieSecure:   a.cfg.SecureCookies(),
		IdleTimeout:    a.cfg.SessionIdleTimeout,
		MaxAge:         a.cfg.SessionMaxAge,
		InstanceName:   a.cfg.InstanceName,
		SyncInterval:   a.cfg.SyncInterval,
		Location:       a.cfg.Location,

		ExportConcurrency: a.cfg.ExportConcurrency,

		Metrics:              a.cfg.Metrics && a.cfg.MetricsAddr == "",
		MetricsToken:         a.cfg.MetricsToken,
		MetricsAccountLabels: a.cfg.MetricsAccountLabels,
	}
	if a.st != nil {
		opts.Ready = func(ctx context.Context) error { return a.st.Pool.Ping(ctx) }
	}

	done := make(chan struct{})
	switch {
	case a.st == nil:
		a.log.Warn("ARCHIVER_DATABASE_URL not set: web UI, archive and scheduler disabled")
		close(done)
	case a.box == nil:
		a.log.Warn("ARCHIVER_MASTER_KEY not set: web UI and scheduler disabled")
		close(done)
	default:
		sy := a.syncer()
		sched := &scheduler.Scheduler{
			Source:      a.st,
			Interval:    a.cfg.SyncInterval,
			Concurrency: a.cfg.SyncConcurrency,
			Logger:      a.log,
			Sync: func(ctx context.Context, id int64) error {
				_, err := sy.SyncAccount(ctx, id, "scheduler")
				return err
			},
		}
		eng := a.restorer(sy)
		opts.Store, opts.Box, opts.Syncer, opts.Scheduler, opts.Restore = a.st, a.box, sy, sched, eng
		cat, err := i18n.Load()
		if err != nil {
			return err
		}
		disp := &notify.Dispatcher{Store: a.st, Box: a.box, Catalog: cat, Instance: a.cfg.InstanceName, BaseURL: a.cfg.BaseURL, Logger: a.log}
		jb := &jobs.Jobs{Store: a.st, Box: a.box, Logger: a.log, UserAgent: "caldav-carddav-archiver/" + version}
		var wg sync.WaitGroup
		wg.Add(4)
		go func() { defer wg.Done(); sched.Run(ctx) }()
		go func() { defer wg.Done(); disp.Run(ctx) }()
		go func() { defer wg.Done(); jb.Run(ctx) }()
		go func() { defer wg.Done(); eng.Worker(ctx) }()
		go func() { wg.Wait(); close(done) }()
		a.log.Info("scheduler started", "interval", a.cfg.SyncInterval.String(), "concurrency", a.cfg.SyncConcurrency)
	}
	srv, err := web.New(opts)
	if err != nil {
		return err
	}
	if a.cfg.Metrics && a.cfg.MetricsAddr != "" {
		if a.st == nil {
			return errors.New("ARCHIVER_METRICS needs ARCHIVER_DATABASE_URL")
		}
		go serveMetrics(ctx, a, srv.MetricsHandler())
	}
	err = srv.Run(ctx)
	<-done
	return err
}

// serveMetrics runs the separate metrics listener (ARCHIVER_METRICS_ADDR).
func serveMetrics(ctx context.Context, a *app, h http.Handler) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", h)
	ms := &http.Server{Addr: a.cfg.MetricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 14}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = ms.Shutdown(sctx)
	}()
	a.log.Info("metrics listening", "addr", a.cfg.MetricsAddr)
	if err := ms.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.log.Error("metrics listener failed", "err", err)
	}
}

func cmdMigrate(ctx context.Context, args []string) error {
	fs := newFlags("migrate", "Apply pending database migrations (serve and all other commands also do this).")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := setup(ctx, false, false)
	if err != nil {
		return err
	}
	defer a.close()
	if a.st == nil {
		return errors.New("ARCHIVER_DATABASE_URL is required")
	}
	fmt.Printf("migrations applied: %d\n", len(a.migrated))
	for _, m := range a.migrated {
		fmt.Println("  " + m)
	}
	return nil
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
