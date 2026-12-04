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

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Options configures the server.
type Options struct {
	Addr           string
	Logger         *slog.Logger
	Version        string
	TrustedProxies []netip.Prefix
	// Ready reports readiness (e.g. DB ping); nil means always ready.
	Ready func(context.Context) error
}

// Server is the HTTP application.
type Server struct {
	opts    Options
	catalog i18n.Catalog
	tmpl    *template.Template
	handler http.Handler
}

// New builds the server and its handler chain.
func New(o Options) (*Server, error) {
	cat, err := i18n.Load()
	if err != nil {
		return nil, err
	}
	tmpl, err := template.ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Server{opts: o, catalog: cat, tmpl: tmpl}

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", s.landing)

	s.handler = chain(mux,
		s.recoverer,
		s.requestID,
		s.securityHeaders,
		s.accessLog,
	)
	return s, nil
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

func (s *Server) landing(w http.ResponseWriter, r *http.Request) {
	lang := i18n.Match(r.Header.Get("Accept-Language"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Add("Vary", "Accept-Language")
	data := map[string]string{
		"Lang":    lang,
		"Name":    s.catalog.T(lang, "app.name"),
		"Title":   s.catalog.T(lang, "landing.title"),
		"Text":    s.catalog.T(lang, "landing.text"),
		"Version": s.opts.Version,
	}
	if err := s.tmpl.ExecuteTemplate(w, "landing.html", data); err != nil {
		s.opts.Logger.Error("render", "err", err)
	}
}
