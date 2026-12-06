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

	ipLimit   *auth.Limiter
	userLimit *auth.Limiter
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
	s := &Server{opts: o, catalog: cat, st: o.Store, ipLimit: auth.NewLimiter(), userLimit: auth.NewLimiter(), now: time.Now,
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
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("GET /static/", s.staticHandler(static))
	if o.Store == nil || o.Box == nil {
		mux.HandleFunc("GET /{$}", s.landing)
		mux.HandleFunc("/", s.notFound)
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
	s.routes(mux)
	if o.Metrics {
		mux.Handle("GET /metrics", s.MetricsHandler())
	}
	s.handler = chain(mux, s.csrf, s.loadSession, s.recoverer, s.requestID, s.securityHeaders, s.accessLog)
	return s, nil
}

func (s *Server) routes(mux *http.ServeMux) {
	h := func(pattern string, lv level, fn authedHandler) { mux.Handle(pattern, s.need(lv, fn)) }

	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("POST /logout", s.logout)
	h("GET /login/2fa", lvPending, s.totpForm)
	h("POST /login/2fa", lvPending, s.totpSubmit)
	h("GET /setup/2fa", lvSetup, s.enrollForm)
	h("POST /setup/2fa", lvSetup, s.enrollSubmit)
	h("GET /password", lvSetup, s.passwordForm)
	h("POST /password", lvSetup, s.passwordSubmit)

	h("GET /{$}", lvUser, s.dashboard)
	h("GET /archive", lvUser, s.archiveAccounts)
	h("GET /archive/accounts/{id}", lvUser, s.archiveAccount)
	h("GET /archive/collections/{id}", lvUser, s.archiveCollection)
	h("GET /archive/items/{id}", lvUser, s.archiveItem)
	h("GET /archive/versions/{id}/download", lvUser, s.downloadVersion)
	h("GET /search", lvUser, s.search)
	h("GET /search/collections", lvUser, s.collectionOptions)
	h("GET /export", lvUser, s.exportForm)
	h("POST /export", lvUser, s.exportZip)

	h("GET /profile", lvUser, s.profile)
	h("POST /profile/language", lvUser, s.profileLanguage)
	h("POST /profile/2fa/disable", lvUser, s.profileDisable2FA)
	h("POST /profile/recovery-codes", lvUser, s.profileRecoveryCodes)
	h("POST /profile/sessions/revoke", lvUser, s.profileRevokeSession)

	h("GET /admin/servers", lvAdmin, s.adminServers)
	h("GET /admin/servers/new", lvAdmin, s.adminServerForm)
	h("POST /admin/servers/new", lvAdmin, s.adminServerSave)
	h("GET /admin/servers/{id}", lvAdmin, s.adminServerForm)
	h("POST /admin/servers/{id}", lvAdmin, s.adminServerSave)
	h("POST /admin/servers/{id}/delete", lvAdmin, s.adminServerDelete)
	h("POST /admin/servers/{id}/api-key", lvAdmin, s.adminServerAPIKey)
	h("POST /admin/servers/{id}/service-account", lvAdmin, s.adminServerServiceAccount)
	h("POST /admin/servers/{id}/test-api", lvAdmin, s.adminServerTestAPI)
	h("POST /admin/servers/{id}/discover", lvAdmin, s.importCreate)
	h("POST /admin/servers/{id}/removed", lvAdmin, s.adminServerRemoved)

	h("GET /admin/import", lvAdmin, s.importStart)
	h("POST /admin/import", lvAdmin, s.importCreate)
	h("GET /admin/import/{id}/accounts", lvAdmin, s.importAccounts)
	h("POST /admin/import/{id}/accounts", lvAdmin, s.importAccountsPost)
	h("GET /admin/import/{id}/auth", lvAdmin, s.importAuth)
	h("POST /admin/import/{id}/auth", lvAdmin, s.importAuthPost)
	h("GET /admin/import/{id}/done", lvAdmin, s.importDone)
	h("POST /admin/import/{id}/sync", lvAdmin, s.importSync)

	h("GET /admin/accounts", lvAdmin, s.adminAccounts)
	h("GET /admin/accounts/new", lvAdmin, s.adminAccountNew)
	h("POST /admin/accounts/new", lvAdmin, s.adminAccountCreate)
	h("GET /admin/accounts/{id}", lvAdmin, s.adminAccount)
	h("POST /admin/accounts/{id}", lvAdmin, s.adminAccountUpdate)
	h("POST /admin/accounts/{id}/secret", lvAdmin, s.adminAccountSecret)
	h("POST /admin/accounts/{id}/enable", lvAdmin, s.adminAccountEnable)
	h("POST /admin/accounts/{id}/disable", lvAdmin, s.adminAccountEnable)
	h("POST /admin/accounts/{id}/test", lvAdmin, s.adminAccountTest)
	h("POST /admin/accounts/{id}/sync", lvAdmin, s.adminAccountSync)
	h("GET /admin/accounts/{id}/status", lvAdmin, s.adminAccountStatus)
	h("POST /admin/accounts/{id}/access", lvAdmin, s.adminAccountAccess)

	h("GET /admin/users", lvAdmin, s.adminUsers)
	h("GET /admin/users/new", lvAdmin, s.adminUserNew)
	h("POST /admin/users/new", lvAdmin, s.adminUserCreate)
	h("GET /admin/users/{id}", lvAdmin, s.adminUser)
	h("POST /admin/users/{id}", lvAdmin, s.adminUserUpdate)
	h("POST /admin/users/{id}/password", lvAdmin, s.adminUserPassword)
	h("POST /admin/users/{id}/disable", lvAdmin, s.adminUserDisable)
	h("POST /admin/users/{id}/enable", lvAdmin, s.adminUserDisable)
	h("POST /admin/users/{id}/reset-2fa", lvAdmin, s.adminUserReset2FA)
	h("POST /admin/users/{id}/delete", lvAdmin, s.adminUserDelete)
	h("POST /admin/users/{id}/access", lvAdmin, s.adminUserAccess)

	h("GET /admin/settings", lvAdmin, s.adminSettings)
	h("POST /admin/settings", lvAdmin, s.adminSettingsSave)

	h("POST /admin/accounts/retest", lvAdmin, s.adminAccountsRetest)
	h("POST /admin/accounts/{id}/auth", lvAdmin, s.adminAccountAuth)
	h("POST /admin/accounts/{id}/retention", lvAdmin, s.adminAccountRetention)
	h("POST /admin/accounts/{id}/retention/run", lvAdmin, s.adminAccountRetentionRun)
	h("POST /admin/accounts/{id}/purge", lvAdmin, s.adminAccountPurge)
	h("POST /admin/import/{id}/retest", lvAdmin, s.importRetest)

	h("GET /admin/guards", lvAdmin, s.adminGuards)
	h("POST /admin/guards/{id}/apply", lvAdmin, s.adminGuardAction)
	h("POST /admin/guards/{id}/keep", lvAdmin, s.adminGuardAction)

	h("GET /admin/notifications", lvAdmin, s.adminNotifications)
	h("POST /admin/notifications/settings", lvAdmin, s.adminNotificationSettings)
	h("GET /admin/notifications/new", lvAdmin, s.adminChannelNew)
	h("POST /admin/notifications/new", lvAdmin, s.adminChannelSave)
	h("GET /admin/notifications/{id}", lvAdmin, s.adminChannel)
	h("POST /admin/notifications/{id}", lvAdmin, s.adminChannelSave)
	h("POST /admin/notifications/{id}/delete", lvAdmin, s.adminChannelDelete)
	h("POST /admin/notifications/{id}/test", lvAdmin, s.adminChannelTest)

	h("GET /admin/restore", lvAdmin, s.restoreJobs)
	h("GET /admin/restore/new", lvAdmin, s.restoreForm)
	h("POST /admin/restore/preview", lvAdmin, s.restorePreview)
	h("POST /admin/restore/start", lvAdmin, s.restoreStart)
	h("GET /admin/restore/{id}", lvAdmin, s.restoreJob)
	h("GET /admin/restore/{id}/progress", lvAdmin, s.restoreProgress)
	h("POST /admin/restore/{id}/cancel", lvAdmin, s.restoreCancel)
	h("POST /admin/accounts/{id}/restore-credential", lvAdmin, s.adminRestoreCredential)
	h("POST /admin/accounts/{id}/restore-test", lvAdmin, s.adminRestoreTest)

	h("GET /admin/audit", lvAdmin, s.adminAudit)
	h("GET /admin/audit.csv", lvAdmin, s.adminAuditCSV)

	mux.HandleFunc("/", s.notFound)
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
