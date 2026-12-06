// SPDX-License-Identifier: AGPL-3.0-only

// Package web contains the HTTP server, middleware and handlers.
package web

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Syncer is the part of syncer.Syncer the UI needs.
type Syncer interface {
	Client(acc store.Account, srv store.Server) (*dav.Client, error)
	Running(ctx context.Context, accountID int64) (bool, error)
}

// Scheduler is the part of scheduler.Scheduler the UI needs.
type Scheduler interface {
	Trigger(accountID int64) bool
	Active(accountID int64) bool
	Status() scheduler.Status
}

// Options configures the server.
type Options struct {
	Addr           string
	Logger         *slog.Logger
	Version        string
	TrustedProxies []netip.Prefix
	// Ready reports readiness (e.g. DB ping); nil means always ready.
	Ready func(context.Context) error

	// Store and Box enable the web UI; without them only a landing page is served.
	Store     *store.Store
	Box       *secrets.Box
	Syncer    Syncer
	Scheduler Scheduler       // nil: no "sync now"
	Restore   *restore.Engine // nil: restore pages show the feature as unavailable

	BaseURL      string
	CookieSecure bool
	IdleTimeout  time.Duration
	MaxAge       time.Duration
	InstanceName string
	SyncInterval time.Duration
	Location     *time.Location // timezone for displayed timestamps, default UTC

	ExportConcurrency int // parallel ZIP exports, default 2

	// Metrics serves /metrics on the main listener (when MetricsAddr is not
	// used); MetricsToken (optional there) is required as bearer token.
	Metrics              bool
	MetricsToken         string
	MetricsAccountLabels string // id or email
}

// Server is the HTTP application.
type Server struct {
	opts       Options
	catalog    i18n.Catalog
	pages      map[string]*template.Template
	staticHash map[string]string
	st         *store.Store
	handler    http.Handler
	trgm       bool          // pg_trgm index present: substring/typo fallback search
	exportSem  chan struct{} // bounds parallel exports

	throttle auth.Throttle // login failure backoff (state in the database)
	// onMissing is called for a missing translation key (tests make it fatal).
	onMissing func(lang, key string)
	now       func() time.Time // TOTP clock (tests advance it)
	mcache    metricsCache
	retestSem chan struct{} // one bulk retest at a time
}

// New builds the server and its handler chain.
func New(o Options) (*Server, error) {
	cat, err := i18n.Load()
	if err != nil {
		return nil, err
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = 2 * time.Hour
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 24 * time.Hour
	}
	if o.InstanceName == "" {
		o.InstanceName = "caldav-carddav-archiver"
	}
	if o.Location == nil {
		o.Location = time.UTC
	}
	if o.ExportConcurrency <= 0 {
		o.ExportConcurrency = 2
	}
	s := &Server{opts: o, catalog: cat, st: o.Store, throttle: auth.DefaultThrottle, now: time.Now,
		exportSem: make(chan struct{}, o.ExportConcurrency), retestSem: make(chan struct{}, 1)}
	s.onMissing = func(lang, key string) { o.Logger.Warn("missing translation", "lang", lang, "key", key) }

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	if err := s.hashStatic(static); err != nil {
		return nil, err
	}
	if err := s.loadTemplates(); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	for _, rt := range s.routeTable(static) {
		if rt.lv == lvPublic {
			mux.HandleFunc(rt.pattern, rt.raw)
		} else {
			mux.Handle(rt.pattern, s.need(rt.lv, rt.h))
		}
	}
	if o.Store == nil || o.Box == nil {
		s.handler = chain(mux, s.recoverer, s.requestID, s.securityHeaders, s.accessLog)
		return s, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.trgm, err = o.Store.HasTrigramIndex(ctx); err != nil {
		return nil, err
	}
	if !s.trgm {
		o.Logger.Info("pg_trgm index not available: search uses full-text matching only (no substring/typo fallback)")
	}
	s.handler = chain(mux, s.csrf, s.loadSession, s.recoverer, s.requestID, s.securityHeaders, s.accessLog)
	return s, nil
}

// route is one entry of the registration table. Every route has an access
// level; lvPublic routes use raw (no session needed), all others go through
// need(lv, h). The route test enumerates this table.
type route struct {
	pattern string
	lv      level
	h       authedHandler
	raw     http.HandlerFunc
}

// routeTable lists every route of the server. Without store or key only the
// probes, static files and the landing page exist.
func (s *Server) routeTable(static fs.FS) []route {
	base := []route{
		{"GET /healthz", lvPublic, nil, s.healthz},
		{"GET /readyz", lvPublic, nil, s.readyz},
		{"GET /static/", lvPublic, nil, s.staticHandler(static).ServeHTTP},
	}
	if s.st == nil || s.opts.Box == nil {
		return append(base, route{"GET /{$}", lvPublic, nil, s.landing}, route{"/", lvPublic, nil, s.notFound})
	}
	if s.opts.Metrics {
		base = append(base, route{"GET /metrics", lvPublic, nil, s.MetricsHandler().ServeHTTP}) // bearer token
	}
	return append(base, []route{
		{"GET /login", lvPublic, nil, s.loginForm},
		{"POST /login", lvPublic, nil, s.loginSubmit},
		{"POST /logout", lvPublic, nil, s.logout},
		{"GET /login/2fa", lvPending, s.totpForm, nil},
		{"POST /login/2fa", lvPending, s.totpSubmit, nil},
		{"GET /setup/2fa", lvSetup, s.enrollForm, nil},
		{"POST /setup/2fa", lvSetup, s.enrollSubmit, nil},
		{"GET /password", lvSetup, s.passwordForm, nil},
		{"POST /password", lvSetup, s.passwordSubmit, nil},

		{"GET /{$}", lvUser, s.dashboard, nil},
		{"GET /archive", lvUser, s.archiveAccounts, nil},
		{"GET /archive/accounts/{id}", lvUser, s.archiveAccount, nil},
		{"GET /archive/collections/{id}", lvUser, s.archiveCollection, nil},
		{"GET /archive/items/{id}", lvUser, s.archiveItem, nil},
		{"GET /archive/versions/{id}/download", lvUser, s.downloadVersion, nil},
		{"GET /search", lvUser, s.search, nil},
		{"GET /search/collections", lvUser, s.collectionOptions, nil},
		{"GET /export", lvUser, s.exportForm, nil},
		{"POST /export", lvUser, s.exportZip, nil},

		{"GET /profile", lvUser, s.profile, nil},
		{"POST /profile/language", lvUser, s.profileLanguage, nil},
		{"POST /profile/2fa/disable", lvUser, s.profileDisable2FA, nil},
		{"POST /profile/recovery-codes", lvUser, s.profileRecoveryCodes, nil},
		{"POST /profile/sessions/revoke", lvUser, s.profileRevokeSession, nil},

		{"GET /admin/servers", lvAdmin, s.adminServers, nil},
		{"GET /admin/servers/new", lvAdmin, s.adminServerForm, nil},
		{"POST /admin/servers/new", lvAdmin, s.adminServerSave, nil},
		{"GET /admin/servers/{id}", lvAdmin, s.adminServerForm, nil},
		{"POST /admin/servers/{id}", lvAdmin, s.adminServerSave, nil},
		{"POST /admin/servers/{id}/delete", lvAdmin, s.adminServerDelete, nil},
		{"POST /admin/servers/{id}/api-key", lvAdmin, s.adminServerAPIKey, nil},
		{"POST /admin/servers/{id}/service-account", lvAdmin, s.adminServerServiceAccount, nil},
		{"POST /admin/servers/{id}/test-api", lvAdmin, s.adminServerTestAPI, nil},
		{"POST /admin/servers/{id}/discover", lvAdmin, s.importCreate, nil},
		{"POST /admin/servers/{id}/removed", lvAdmin, s.adminServerRemoved, nil},

		{"GET /admin/import", lvAdmin, s.importStart, nil},
		{"POST /admin/import", lvAdmin, s.importCreate, nil},
		{"GET /admin/import/{id}/accounts", lvAdmin, s.importAccounts, nil},
		{"POST /admin/import/{id}/accounts", lvAdmin, s.importAccountsPost, nil},
		{"GET /admin/import/{id}/auth", lvAdmin, s.importAuth, nil},
		{"POST /admin/import/{id}/auth", lvAdmin, s.importAuthPost, nil},
		{"GET /admin/import/{id}/done", lvAdmin, s.importDone, nil},
		{"POST /admin/import/{id}/sync", lvAdmin, s.importSync, nil},

		{"GET /admin/accounts", lvAdmin, s.adminAccounts, nil},
		{"GET /admin/accounts/new", lvAdmin, s.adminAccountNew, nil},
		{"POST /admin/accounts/new", lvAdmin, s.adminAccountCreate, nil},
		{"GET /admin/accounts/{id}", lvAdmin, s.adminAccount, nil},
		{"POST /admin/accounts/{id}", lvAdmin, s.adminAccountUpdate, nil},
		{"POST /admin/accounts/{id}/secret", lvAdmin, s.adminAccountSecret, nil},
		{"POST /admin/accounts/{id}/enable", lvAdmin, s.adminAccountEnable, nil},
		{"POST /admin/accounts/{id}/disable", lvAdmin, s.adminAccountEnable, nil},
		{"POST /admin/accounts/{id}/test", lvAdmin, s.adminAccountTest, nil},
		{"POST /admin/accounts/{id}/sync", lvAdmin, s.adminAccountSync, nil},
		{"GET /admin/accounts/{id}/status", lvAdmin, s.adminAccountStatus, nil},
		{"POST /admin/accounts/{id}/access", lvAdmin, s.adminAccountAccess, nil},

		{"GET /admin/users", lvAdmin, s.adminUsers, nil},
		{"GET /admin/users/new", lvAdmin, s.adminUserNew, nil},
		{"POST /admin/users/new", lvAdmin, s.adminUserCreate, nil},
		{"GET /admin/users/{id}", lvAdmin, s.adminUser, nil},
		{"POST /admin/users/{id}", lvAdmin, s.adminUserUpdate, nil},
		{"POST /admin/users/{id}/password", lvAdmin, s.adminUserPassword, nil},
		{"POST /admin/users/{id}/disable", lvAdmin, s.adminUserDisable, nil},
		{"POST /admin/users/{id}/enable", lvAdmin, s.adminUserDisable, nil},
		{"POST /admin/users/{id}/reset-2fa", lvAdmin, s.adminUserReset2FA, nil},
		{"POST /admin/users/{id}/delete", lvAdmin, s.adminUserDelete, nil},
		{"POST /admin/users/{id}/access", lvAdmin, s.adminUserAccess, nil},

		{"GET /admin/settings", lvAdmin, s.adminSettings, nil},
		{"POST /admin/settings", lvAdmin, s.adminSettingsSave, nil},

		{"POST /admin/accounts/retest", lvAdmin, s.adminAccountsRetest, nil},
		{"POST /admin/accounts/{id}/auth", lvAdmin, s.adminAccountAuth, nil},
		{"POST /admin/accounts/{id}/retention", lvAdmin, s.adminAccountRetention, nil},
		{"POST /admin/accounts/{id}/retention/run", lvAdmin, s.adminAccountRetentionRun, nil},
		{"POST /admin/accounts/{id}/purge", lvAdmin, s.adminAccountPurge, nil},
		{"POST /admin/import/{id}/retest", lvAdmin, s.importRetest, nil},

		{"GET /admin/guards", lvAdmin, s.adminGuards, nil},
		{"POST /admin/guards/{id}/apply", lvAdmin, s.adminGuardAction, nil},
		{"POST /admin/guards/{id}/keep", lvAdmin, s.adminGuardAction, nil},

		{"GET /admin/notifications", lvAdmin, s.adminNotifications, nil},
		{"POST /admin/notifications/settings", lvAdmin, s.adminNotificationSettings, nil},
		{"GET /admin/notifications/new", lvAdmin, s.adminChannelNew, nil},
		{"POST /admin/notifications/new", lvAdmin, s.adminChannelSave, nil},
		{"GET /admin/notifications/{id}", lvAdmin, s.adminChannel, nil},
		{"POST /admin/notifications/{id}", lvAdmin, s.adminChannelSave, nil},
		{"POST /admin/notifications/{id}/delete", lvAdmin, s.adminChannelDelete, nil},
		{"POST /admin/notifications/{id}/test", lvAdmin, s.adminChannelTest, nil},

		{"GET /admin/restore", lvAdmin, s.restoreJobs, nil},
		{"GET /admin/restore/new", lvAdmin, s.restoreForm, nil},
		{"POST /admin/restore/preview", lvAdmin, s.restorePreview, nil},
		{"POST /admin/restore/start", lvAdmin, s.restoreStart, nil},
		{"GET /admin/restore/{id}", lvAdmin, s.restoreJob, nil},
		{"GET /admin/restore/{id}/progress", lvAdmin, s.restoreProgress, nil},
		{"POST /admin/restore/{id}/cancel", lvAdmin, s.restoreCancel, nil},
		{"POST /admin/accounts/{id}/restore-credential", lvAdmin, s.adminRestoreCredential, nil},
		{"POST /admin/accounts/{id}/restore-test", lvAdmin, s.adminRestoreTest, nil},

		{"GET /admin/audit", lvAdmin, s.adminAudit, nil},
		{"GET /admin/audit.csv", lvAdmin, s.adminAuditCSV, nil},

		{"/", lvPublic, nil, s.notFound},
	}...)
}

// Handler returns the root handler (useful for tests).
func (s *Server) Handler() http.Handler { return s.handler }

// Run serves until ctx is canceled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.opts.Addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 16,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	if s.st != nil {
		go s.cleanupSessions(ctx)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	s.opts.Logger.Info("listening", "addr", s.opts.Addr, "version", s.opts.Version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// ctx is already canceled; shutdown needs a fresh deadline.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) cleanupSessions(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		if n, err := s.st.DeleteExpiredSessions(ctx, s.opts.IdleTimeout); err != nil && ctx.Err() == nil {
			s.opts.Logger.Warn("session cleanup failed", "err", err)
		} else if n > 0 {
			s.opts.Logger.Debug("expired sessions removed", "count", n)
		}
		if _, err := s.st.DeleteOldThrottle(ctx, s.throttle.Window); err != nil && ctx.Err() == nil {
			s.opts.Logger.Warn("login throttle cleanup failed", "err", err)
		}
		if _, err := s.st.DeleteExpiredWizards(ctx); err != nil && ctx.Err() == nil {
			s.opts.Logger.Warn("import wizard cleanup failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if s.opts.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.opts.Ready(ctx); err != nil {
			s.opts.Logger.Warn("not ready", "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready\n"))
			return
		}
	}
	_, _ = w.Write([]byte("ok\n"))
}

// landing is shown when the database or master key is not configured.
func (s *Server) landing(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "landing", s.page(r, "landing.title", nil))
}
