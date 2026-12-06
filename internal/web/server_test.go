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
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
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
	// An https base URL enables HSTS even behind an untrusted proxy.
	hs := newTestServer(t, Options{BaseURL: "https://archive.example"})
	if do(hs, newReq("/", nil)).Header().Get("Strict-Transport-Security") == "" {
		t.Error("https base URL: HSTS missing")
	}
	if h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Error("missing CORP")
	}
}

func TestLandingLanguage(t *testing.T) {
	s := newTestServer(t, Options{})
	for accept, want := range map[string]string{
		"de-DE,de;q=0.9": "Nicht konfiguriert",
		"en-US":          "Not configured",
		"":               "Not configured",
		"fr":             "Not configured",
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

func TestStaticCaching(t *testing.T) {
	s := newTestServer(t, Options{})
	u := s.staticURL("app.css")
	rec := do(s, newReq(u, nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("%s: %d %v", u, rec.Code, rec.Header())
	}
	etag := rec.Header().Get("ETag")
	// Without (or with a stale) hash: revalidate; If-None-Match gives 304.
	req := newReq("/static/app.css", nil)
	req.Header.Set("If-None-Match", etag)
	rec = do(s, req)
	if rec.Code != 304 || !strings.Contains(rec.Header().Get("Cache-Control"), "must-revalidate") {
		t.Fatalf("revalidation: %d %v", rec.Code, rec.Header())
	}
	if rec := do(s, newReq("/static/nope.js", nil)); rec.Code != 404 {
		t.Fatalf("missing asset: %d", rec.Code)
	}
}

func TestClientIP(t *testing.T) {
	s := newTestServer(t, Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	for _, tc := range []struct{ peer, xff, want string }{
		{"203.0.113.9:1", "1.2.3.4", "203.0.113.9"},             // untrusted peer: header ignored
		{"10.0.0.1:1", "1.2.3.4", "1.2.3.4"},                    // trusted proxy
		{"10.0.0.1:1", "6.6.6.6, 1.2.3.4, 10.0.0.2", "1.2.3.4"}, // rightmost untrusted hop, spoofed left part ignored
		{"10.0.0.1:1", "", "10.0.0.1"},
		{"10.0.0.1:1", "garbage", "10.0.0.1"},
		{"[::ffff:10.0.0.1]:1", "2001:db8::1", "2001:db8::1"},
	} {
		req := newReq("/", nil)
		req.RemoteAddr = tc.peer
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := s.clientIP(req); got != tc.want {
			t.Errorf("%+v: got %s", tc, got)
		}
	}
}

func TestSessionValid(t *testing.T) {
	now := time.Now()
	idle := 2 * time.Hour
	for name, tc := range map[string]struct {
		lastSeen, expires time.Time
		want              bool
	}{
		"fresh":            {now.Add(-time.Minute), now.Add(time.Hour), true},
		"idle expired":     {now.Add(-idle - time.Second), now.Add(time.Hour), false},
		"absolute expired": {now.Add(-time.Minute), now.Add(-time.Second), false},
	} {
		if got := sessionValid(store.Session{LastSeenAt: tc.lastSeen, ExpiresAt: tc.expires}, now, idle); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestCSRFAndOrigin(t *testing.T) {
	s := newTestServer(t, Options{BaseURL: "https://archive.example"})
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h := s.csrf(ok)
	withAuth := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), authKey, &Auth{Session: store.Session{CSRF: "secret-token"}}))
	}
	post := func(path, body string) *http.Request {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}
	for _, tc := range []struct {
		name string
		req  func() *http.Request
		want int
	}{
		{"GET passes", func() *http.Request { return newReq("/x", nil) }, 204},
		{"token ok", func() *http.Request { return withAuth(post("/x", "csrf_token=secret-token")) }, 204},
		{"header token ok", func() *http.Request {
			r := withAuth(post("/x", ""))
			r.Header.Set("X-CSRF-Token", "secret-token")
			return r
		}, 204},
		{"missing token", func() *http.Request { return withAuth(post("/x", "")) }, 403},
		{"wrong token", func() *http.Request { return withAuth(post("/x", "csrf_token=nope")) }, 403},
		{"cross-site fetch metadata", func() *http.Request {
			r := withAuth(post("/x", "csrf_token=secret-token"))
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			return r
		}, 403},
		{"foreign origin", func() *http.Request {
			r := withAuth(post("/x", "csrf_token=secret-token"))
			r.Header.Set("Origin", "https://evil.example")
			return r
		}, 403},
		{"same origin", func() *http.Request {
			r := withAuth(post("/x", "csrf_token=secret-token"))
			r.Header.Set("Origin", "https://archive.example")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			return r
		}, 204},
		{"login without session", func() *http.Request { return post("/login", "") }, 204},
		{"login cross-site", func() *http.Request {
			r := post("/login", "")
			r.Header.Set("Origin", "https://evil.example")
			return r
		}, 403},
		{"other POST without session", func() *http.Request { return post("/logout", "") }, 403},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, tc.req())
		if rec.Code != tc.want {
			t.Errorf("%s: %d want %d", tc.name, rec.Code, tc.want)
		}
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
