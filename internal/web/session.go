// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

const (
	langCookie        = "cca_lang"
	pendingSessionTTL = 10 * time.Minute // password ok, waiting for the second factor
	maxFormBytes      = 1 << 20
)

// Auth is the authenticated request state.
type Auth struct {
	Session store.Session
	User    store.User
}

const authKey ctxKey = 2

func authFrom(r *http.Request) *Auth {
	a, _ := r.Context().Value(authKey).(*Auth)
	return a
}

func (s *Server) cookieName() string {
	if s.opts.CookieSecure {
		return "__Host-cca_session" // requires Secure, Path=/ and no Domain
	}
	return "cca_session"
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails on supported platforms (Go 1.24+ panics instead)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sessionID(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// sessionValid applies the absolute and idle timeouts.
func sessionValid(x store.Session, now time.Time, idle time.Duration) bool {
	return now.Before(x.ExpiresAt) && now.Before(x.LastSeenAt.Add(idle))
}

// startSession creates a new session (new id: no fixation), sets the cookie
// and deletes the request's previous session, if any.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID int64, state string) (store.Session, error) {
	token := randomToken()
	ttl := s.opts.MaxAge
	if state == store.SessionPending2FA {
		ttl = min(ttl, pendingSessionTTL)
	}
	ua := r.UserAgent()
	if len(ua) > 256 {
		ua = ua[:256]
	}
	x := store.Session{
		ID: sessionID(token), UserID: userID, State: state, CSRF: randomToken(),
		ExpiresAt: time.Now().Add(ttl), IP: s.clientIP(r), UserAgent: ua,
	}
	if err := s.st.CreateSession(r.Context(), x); err != nil {
		return x, err
	}
	if old := s.cookieToken(r); old != "" {
		_ = s.st.DeleteSession(r.Context(), sessionID(old))
	}
	// Secure follows ARCHIVER_COOKIE_SECURE / an https ARCHIVER_BASE_URL.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // see above
		Name: s.cookieName(), Value: token, Path: "/", HttpOnly: true, Secure: s.opts.CookieSecure,
		SameSite: http.SameSiteStrictMode,
	})
	return x, nil
}

func (s *Server) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure follows ARCHIVER_COOKIE_SECURE
		Name: s.cookieName(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.opts.CookieSecure,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) cookieToken(r *http.Request) string {
	c, err := r.Cookie(s.cookieName())
	if err != nil || len(c.Value) != 43 { // base64url of 32 bytes
		return ""
	}
	return c.Value
}

// loadSession attaches a valid session and its user to the request context.
func (s *Server) loadSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := s.cookieToken(r)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		id := sessionID(token)
		x, u, err := s.st.SessionWithUser(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.clearCookie(w)
			next.ServeHTTP(w, r)
			return
		case err != nil:
			s.serverError(w, r, err)
			return
		}
		now := time.Now()
		if !sessionValid(x, now, s.opts.IdleTimeout) || u.Disabled {
			_ = s.st.DeleteSession(r.Context(), id)
			s.clearCookie(w)
			next.ServeHTTP(w, r)
			return
		}
		if now.Sub(x.LastSeenAt) > time.Minute { // limit writes
			if err := s.st.TouchSession(r.Context(), id); err != nil {
				s.serverError(w, r, err)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authKey, &Auth{Session: x, User: u})))
	})
}

// csrf protects every non-GET request: the browser must declare a
// same-origin request (Sec-Fetch-Site / Origin) and, with a session, the
// per-session synchronizer token must match (form field or X-CSRF-Token
// header for htmx). Only the login form is accepted without a session.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		if !s.sameOrigin(r) {
			s.opts.Logger.Warn("csrf: cross-origin request rejected", "request_id", RequestID(r.Context()), "path", r.URL.Path)
			s.forbidden(w, r)
			return
		}
		a := authFrom(r)
		if a == nil {
			if r.URL.Path == "/login" {
				next.ServeHTTP(w, r)
				return
			}
			s.forbidden(w, r)
			return
		}
		tok := r.Header.Get("X-CSRF-Token")
		if tok == "" {
			tok = r.PostFormValue("csrf_token")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(a.Session.CSRF)) != 1 {
			s.opts.Logger.Warn("csrf: token mismatch", "request_id", RequestID(r.Context()), "path", r.URL.Path)
			s.forbidden(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sameOrigin uses Fetch metadata, then Origin. Requests with neither header
// come from non-browser clients, which cannot be driven by a foreign site.
func (s *Server) sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "same-origin"
	}
	if o := r.Header.Get("Origin"); o != "" {
		return o == s.expectedOrigin(r)
	}
	return true
}

func (s *Server) expectedOrigin(r *http.Request) string {
	if s.opts.BaseURL != "" {
		if u, err := url.Parse(s.opts.BaseURL); err == nil {
			return u.Scheme + "://" + u.Host
		}
	}
	scheme := "http"
	if s.isTLS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (s *Server) trusted(ip netip.Addr) bool {
	for _, p := range s.opts.TrustedProxies {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP is the peer address, or - only when the peer is a trusted proxy -
// the rightmost untrusted address in X-Forwarded-For.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if !s.trusted(peer) {
		return peer.String()
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	ip := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		ip = a.Unmap()
		if !s.trusted(ip) {
			break
		}
	}
	return ip.String()
}

// access levels for routes.
type level int

const (
	lvPublic  level = iota - 1 // no session needed (login, probes, static, token-protected metrics)
	lvPending                  // password verified, second factor outstanding
	lvSetup                    // logged in; forced password change / 2FA enrollment pages
	lvUser                     // fully logged in (gates passed)
	lvAdmin                    // lvUser + admin role
)

type authedHandler func(w http.ResponseWriter, r *http.Request, a *Auth)

// need wraps h with the authentication and authorization check for lv.
func (s *Server) need(lv level, h authedHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := authFrom(r)
		if a == nil {
			if r.Method == http.MethodGet && r.Header.Get("HX-Request") == "" {
				redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()))
			} else {
				redirect(w, r, "/login")
			}
			return
		}
		pending := a.Session.State == store.SessionPending2FA
		switch {
		case lv == lvPending && !pending:
			redirect(w, r, "/")
			return
		case lv != lvPending && pending:
			redirect(w, r, "/login/2fa")
			return
		}
		if lv >= lvUser {
			if a.User.MustChangePassword {
				redirect(w, r, "/password")
				return
			}
			need, err := s.needs2FA(r.Context(), &a.User)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			if need && !a.User.TOTPEnabled {
				redirect(w, r, "/setup/2fa")
				return
			}
		}
		if lv == lvAdmin && !a.User.IsAdmin() {
			s.forbidden(w, r)
			return
		}
		h(w, r, a)
	})
}

// needs2FA: mandatory for admins, and for everyone if the setting is on.
func (s *Server) needs2FA(ctx context.Context, u *store.User) (bool, error) {
	if u.IsAdmin() {
		return true, nil
	}
	return s.st.BoolSetting(ctx, store.SettingRequire2FA)
}
