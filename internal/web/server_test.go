// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func newTestServer(t *testing.T, o Options) *Server {
	t.Helper()
	o.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newReq(path string, _ io.Reader) *http.Request {
	return httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
}

func do(s *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	rec := do(newTestServer(t, Options{}), newReq("/healthz", nil))
	if rec.Code != 200 || rec.Body.String() != "ok\n" {
		t.Fatalf("%d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing request id")
	}
}

func TestReadyz(t *testing.T) {
	if rec := do(newTestServer(t, Options{}), newReq("/readyz", nil)); rec.Code != 200 {
		t.Fatalf("no DB: %d", rec.Code)
	}
	s := newTestServer(t, Options{Ready: func(context.Context) error { return errors.New("down") }})
	if rec := do(s, newReq("/readyz", nil)); rec.Code != 503 {
		t.Fatalf("db down: %d", rec.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	s := newTestServer(t, Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	rec := do(s, newReq("/", nil))
	h := rec.Header()
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-") {
		t.Errorf("CSP must not allow unsafe-*: %s", csp)
	}
	for k, v := range map[string]string{"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY"} {
		if h.Get(k) != v {
			t.Errorf("%s=%q", k, h.Get(k))
		}
	}
	if h.Get("Permissions-Policy") == "" {
		t.Error("missing Permissions-Policy")
	}
	if h.Get("Strict-Transport-Security") != "" {
		t.Error("HSTS must not be set on plain HTTP")
	}

	// X-Forwarded-Proto from an untrusted peer is ignored; from a trusted proxy it enables HSTS.
	for peer, wantHSTS := range map[string]bool{"203.0.113.9:1234": false, "10.1.2.3:1234": true} {
		req := newReq("/", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-Proto", "https")
		if got := do(s, req).Header().Get("Strict-Transport-Security") != ""; got != wantHSTS {
			t.Errorf("peer %s: HSTS=%v want %v", peer, got, wantHSTS)
		}
	}
}

func TestLandingLanguage(t *testing.T) {
	s := newTestServer(t, Options{})
	for accept, want := range map[string]string{
		"de-DE,de;q=0.9": "Im Aufbau",
		"en-US":          "Under construction",
		"":               "Under construction",
		"fr":             "Under construction",
	} {
		req := newReq("/", nil)
		if accept != "" {
			req.Header.Set("Accept-Language", accept)
		}
		if body := do(s, req).Body.String(); !strings.Contains(body, want) {
			t.Errorf("Accept-Language %q: body lacks %q", accept, want)
		}
	}
}

func TestStaticAndNotFound(t *testing.T) {
	s := newTestServer(t, Options{})
	rec := do(s, newReq("/static/htmx.min.js", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "htmx") {
		t.Fatalf("htmx: %d", rec.Code)
	}
	if rec := do(s, newReq("/nope", nil)); rec.Code != 404 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestPanicRecovery(t *testing.T) {
	s := newTestServer(t, Options{})
	h := chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }), s.recoverer, s.requestID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newReq("/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("%d %q", rec.Code, rec.Body.String())
	}
}
