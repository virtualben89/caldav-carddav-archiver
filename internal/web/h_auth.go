// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Account lockout in the database (in addition to the in-memory throttle).
const (
	lockoutFailures = 10
	lockoutDuration = 15 * time.Minute
)

func (s *Server) audit(ctx context.Context, actor, action, targetType, targetID string, details map[string]any) {
	if err := store.Audit(context.WithoutCancel(ctx), s.st.Pool, actor, action, targetType, targetID, details); err != nil {
		s.opts.Logger.Error("audit log write failed", "action", action, "err", err)
	}
}

// notifyLockout queues the "login lockout" notification (rate limited to
// one per user and lockout period).
func (s *Server) notifyLockout(ctx context.Context, u store.User, ip string) {
	if _, err := s.st.Emit(context.WithoutCancel(ctx), store.Event{Kind: store.EvLoginLockout, Severity: "warning",
		Open: "lockout:user:" + itoa(u.ID), OpenFor: lockoutDuration,
		Params: map[string]any{"user_id": u.ID, "username": u.Username, "ip": ip}}); err != nil {
		s.opts.Logger.Error("queueing lockout notification failed", "err", err)
	}
}

// blocked reports whether any key is throttled. The state is shared by all
// instances through the database; on a database error it fails closed.
func (s *Server) blocked(ctx context.Context, keys ...string) bool {
	now, fails, err := s.st.ThrottleFailures(ctx, keys, s.throttle.Window, auth.MaxTracked)
	if err != nil {
		s.opts.Logger.Error("login throttle check failed", "err", err)
		return true
	}
	for _, k := range keys {
		if s.throttle.Blocked(fails[k], now) > 0 {
			return true
		}
	}
	return false
}

// fail records a failed attempt for every key.
func (s *Server) fail(ctx context.Context, keys ...string) {
	if err := s.st.ThrottleFail(context.WithoutCancel(ctx), keys...); err != nil {
		s.opts.Logger.Error("recording login failure failed", "err", err)
	}
}

func (s *Server) resetThrottle(ctx context.Context, key string) {
	if err := s.st.ThrottleReset(context.WithoutCancel(ctx), key); err != nil {
		s.opts.Logger.Error("resetting login throttle failed", "err", err)
	}
}

// safeNext only allows local absolute paths (no scheme, host or "//").
// Browsers drop tabs and newlines from URLs and treat "\" like "/", so
// "/\t/evil" would become "//evil": any control character, space or
// backslash is refused, and the result must parse as a bare path.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.IndexFunc(next, func(r rune) bool { return r <= ' ' || r == '\\' || r == 0x7f }) >= 0 {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return next
}

type loginData struct {
	Next     string
	Username string
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if l := r.URL.Query().Get("lang"); validLang(l) {
		// Secure follows ARCHIVER_COOKIE_SECURE (plain-http setups cannot use it).
		http.SetCookie(w, &http.Cookie{Name: langCookie, Value: l, Path: "/", MaxAge: 365 * 24 * 3600, //nolint:gosec // see above
			HttpOnly: true, Secure: s.opts.CookieSecure, SameSite: http.SameSiteStrictMode})
		q := r.URL.Query()
		q.Del("lang")
		target := "/login"
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		http.Redirect(w, r, target, http.StatusSeeOther) //nolint:gosec // fixed local path, query re-encoded
		return
	}
	if a := authFrom(r); a != nil {
		if a.Session.State == store.SessionPending2FA {
			redirect(w, r, "/login/2fa")
		} else {
			redirect(w, r, "/")
		}
		return
	}
	s.render(w, r, http.StatusOK, "login", s.page(r, "login.title", loginData{Next: safeNext(r.URL.Query().Get("next"))}))
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ip := s.clientIP(r)
	username := strings.TrimSpace(r.PostFormValue("username"))
	if len(username) > 64 {
		username = username[:64]
	}
	pw := r.PostFormValue("password")
	next := safeNext(r.PostFormValue("next"))
	ipKey, userKey := "ip:"+ip, "u:"+strings.ToLower(username)
	fail := func(status int, key string) {
		p := s.page(r, "login.title", loginData{Next: next, Username: username})
		p.Error = key
		s.render(w, r, status, "login", p)
	}

	if s.blocked(ctx, ipKey, userKey) {
		s.opts.Logger.Warn("login throttled", "ip", ip)
		fail(http.StatusTooManyRequests, "login.throttled")
		return
	}
	if len(pw) > 4*auth.MaxPasswordLen {
		pw = pw[:4*auth.MaxPasswordLen] // bound hashing cost; such a password cannot match anyway
	}
	u, err := s.st.GetUserByUsername(ctx, username)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	reason := ""
	switch {
	case err != nil:
		auth.DummyVerify(pw) // same work as for a real user: no enumeration via timing
		reason = "unknown_user"
	default:
		ok, rehash := auth.VerifyPassword(u.PasswordHash, pw)
		locked := u.LockedUntil != nil && time.Now().Before(*u.LockedUntil)
		switch {
		case !ok:
			reason = "bad_password"
			if !locked {
				nowLocked, err := s.st.RecordLoginFailure(ctx, u.ID, lockoutFailures, lockoutDuration)
				if err != nil {
					s.serverError(w, r, err)
					return
				}
				if nowLocked {
					s.notifyLockout(ctx, u, ip)
				}
			}
		case locked:
			reason = "locked"
		case u.Disabled:
			reason = "disabled"
		case rehash:
			if h, err := auth.HashPassword(pw); err == nil {
				_ = s.st.UpdatePasswordHash(ctx, u.ID, h)
			}
		}
	}
	if reason != "" {
		metrics.LoginFailures.Inc()
		s.fail(ctx, ipKey, userKey)
		tid := ""
		if u.ID != 0 {
			tid = itoa(u.ID)
		}
		s.audit(ctx, "anonymous", "login.failure", "user", tid, map[string]any{"username": username, "ip": ip, "reason": reason})
		fail(http.StatusUnauthorized, "login.failed")
		return
	}
	s.resetThrottle(ctx, userKey)

	state := store.SessionActive
	if u.TOTPEnabled {
		state = store.SessionPending2FA
	}
	if _, err := s.startSession(w, r, u.ID, state); err != nil {
		s.serverError(w, r, err)
		return
	}
	if state == store.SessionPending2FA {
		redirect(w, r, "/login/2fa?next="+urlQuery(next))
		return
	}
	if err := s.st.RecordLogin(ctx, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(ctx, u.Actor(), "login.success", "user", itoa(u.ID), map[string]any{"ip": ip, "method": "password"})
	redirect(w, r, next)
}

func (s *Server) totpForm(w http.ResponseWriter, r *http.Request, _ *Auth) {
	s.render(w, r, http.StatusOK, "totp", s.page(r, "totp.title", loginData{Next: safeNext(r.URL.Query().Get("next"))}))
}

func (s *Server) totpSubmit(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	ip := s.clientIP(r)
	u := &a.User
	ipKey, userKey := "ip:"+ip, "2fa:"+itoa(u.ID)
	next := safeNext(r.PostFormValue("next"))
	fail := func(status int, key string) {
		p := s.page(r, "totp.title", loginData{Next: next})
		p.Error = key
		s.render(w, r, status, "totp", p)
	}
	if s.blocked(ctx, ipKey, userKey) {
		fail(http.StatusTooManyRequests, "login.throttled")
		return
	}
	code := strings.Join(strings.Fields(r.PostFormValue("code")), "")
	if len(code) > 64 {
		code = code[:64]
	}
	method, ok := "", false
	locked := u.LockedUntil != nil && time.Now().Before(*u.LockedUntil)
	if !locked {
		switch {
		case len(code) == auth.TOTPDigits:
			method = "totp"
			secret, err := u.TOTPSecret(s.opts.Box)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			if step, match := auth.VerifyTOTP(secret, code, s.now(), u.TOTPLastStep); match {
				// Atomic: a concurrent request with the same code loses.
				if ok, err = s.st.UseTOTPStep(ctx, u.ID, step); err != nil {
					s.serverError(w, r, err)
					return
				}
			}
		case code != "":
			method = "recovery_code"
			var err error
			if ok, err = s.st.UseRecoveryCode(ctx, u.Actor(), u.ID, auth.HashRecoveryCode(code)); err != nil {
				s.serverError(w, r, err)
				return
			}
		}
	}
	if !ok {
		metrics.LoginFailures.Inc()
		s.fail(ctx, ipKey, userKey)
		nowLocked := locked
		if !locked {
			var err error
			if nowLocked, err = s.st.RecordLoginFailure(ctx, u.ID, lockoutFailures, lockoutDuration); err != nil {
				s.serverError(w, r, err)
				return
			}
			if nowLocked {
				s.notifyLockout(ctx, *u, ip)
			}
		}
		s.audit(ctx, u.Actor(), "login.failure", "user", itoa(u.ID), map[string]any{"ip": ip, "reason": "second_factor", "method": method})
		if nowLocked {
			_ = s.st.DeleteSession(ctx, a.Session.ID)
			s.clearCookie(w)
			redirect(w, r, "/login")
			return
		}
		fail(http.StatusUnauthorized, "totp.failed")
		return
	}
	s.resetThrottle(ctx, userKey)
	if _, err := s.startSession(w, r, u.ID, store.SessionActive); err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.st.RecordLogin(ctx, u.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.audit(ctx, u.Actor(), "login.success", "user", itoa(u.ID), map[string]any{"ip": ip, "method": method})
	redirect(w, r, next)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if a := authFrom(r); a != nil {
		_ = s.st.DeleteSession(r.Context(), a.Session.ID)
		s.audit(r.Context(), a.User.Actor(), "logout", "user", itoa(a.User.ID), nil)
	}
	s.clearCookie(w)
	redirect(w, r, "/login")
}

type enrollData struct {
	QR     template.HTML
	Secret string
	Forced bool
}

func (s *Server) enrollForm(w http.ResponseWriter, r *http.Request, a *Auth) {
	if a.User.TOTPEnabled {
		redirect(w, r, "/profile")
		return
	}
	s.renderEnroll(w, r, a, http.StatusOK, "")
}

func (s *Server) renderEnroll(w http.ResponseWriter, r *http.Request, a *Auth, status int, errKey string) {
	ctx := r.Context()
	u := a.User
	if !u.TOTPPending {
		secret, err := auth.NewTOTPSecret()
		if err == nil {
			err = s.st.SetPendingTOTP(ctx, s.opts.Box, u.ID, secret)
		}
		if err == nil {
			u, err = s.st.GetUser(ctx, u.ID)
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	secret, err := u.TOTPSecret(s.opts.Box)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	qr, err := qrSVG(auth.TOTPURI(s.opts.InstanceName, u.Username, secret))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	forced, err := s.needs2FA(ctx, &u)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := s.page(r, "enroll.title", enrollData{QR: qr, Secret: groupSecret(auth.EncodeSecret(secret)), Forced: forced})
	p.Error = errKey
	s.render(w, r, status, "enroll", p)
}

// groupSecret splits the base32 secret into blocks of 4 for manual entry.
func groupSecret(s string) string {
	var b strings.Builder
	for i, c := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (s *Server) enrollSubmit(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	u := a.User
	if u.TOTPEnabled {
		redirect(w, r, "/profile")
		return
	}
	key := "enroll:" + itoa(u.ID)
	if s.blocked(ctx, key) {
		s.renderEnroll(w, r, a, http.StatusTooManyRequests, "login.throttled")
		return
	}
	secret, err := u.TOTPSecret(s.opts.Box)
	if err != nil {
		redirect(w, r, "/setup/2fa") // no pending secret yet
		return
	}
	step, ok := auth.VerifyTOTP(secret, strings.Join(strings.Fields(r.PostFormValue("code")), ""), s.now(), 0)
	if !ok {
		s.fail(ctx, key)
		s.renderEnroll(w, r, a, http.StatusUnprocessableEntity, "enroll.failed")
		return
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.st.EnableTOTP(ctx, u.Actor(), u.ID, step, hashes); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.resetThrottle(ctx, key)
	// New session id once the second factor is established.
	x, err := s.startSession(w, r, u.ID, store.SessionActive)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderCodes(w, r, a, x.CSRF, codes)
}

func newRecoveryCodes() ([]string, [][]byte, error) {
	codes, err := auth.NewRecoveryCodes()
	if err != nil {
		return nil, nil, err
	}
	hashes := make([][]byte, len(codes))
	for i, c := range codes {
		hashes[i] = auth.HashRecoveryCode(c)
	}
	return codes, hashes, nil
}

// renderCodes shows freshly generated recovery codes exactly once. The
// page is rendered directly (no redirect) and marked no-store.
func (s *Server) renderCodes(w http.ResponseWriter, r *http.Request, a *Auth, csrf string, codes []string) {
	p := s.page(r, "codes.title", codes)
	p.User = &a.User
	p.User.TOTPEnabled = true
	p.CSRF = csrf
	s.render(w, r, http.StatusOK, "recovery_codes", p)
}

type passwordData struct{ Forced bool }

func (s *Server) passwordForm(w http.ResponseWriter, r *http.Request, a *Auth) {
	s.render(w, r, http.StatusOK, "password", s.page(r, "password.title", passwordData{Forced: a.User.MustChangePassword}))
}

func (s *Server) passwordSubmit(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	u := &a.User
	fail := func(status int, key string) {
		p := s.page(r, "password.title", passwordData{Forced: u.MustChangePassword})
		p.Error = key
		s.render(w, r, status, "password", p)
	}
	key := "pw:" + itoa(u.ID)
	if s.blocked(ctx, key) {
		fail(http.StatusTooManyRequests, "login.throttled")
		return
	}
	cur, pw, confirm := r.PostFormValue("current"), r.PostFormValue("new"), r.PostFormValue("confirm")
	if len(cur) > 4*auth.MaxPasswordLen {
		cur = ""
	}
	if ok, _ := auth.VerifyPassword(u.PasswordHash, cur); !ok {
		s.fail(ctx, key)
		fail(http.StatusUnprocessableEntity, "password.wrong_current")
		return
	}
	switch {
	case auth.ValidatePassword(pw) != nil:
		fail(http.StatusUnprocessableEntity, "password.policy")
		return
	case pw != confirm:
		fail(http.StatusUnprocessableEntity, "password.mismatch")
		return
	case pw == cur:
		fail(http.StatusUnprocessableEntity, "password.same")
		return
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Revokes every session of the user, then issues a fresh one.
	if err := s.st.SetPassword(ctx, u.Actor(), "user.password_change", u.ID, h, false, nil); err != nil {
		s.serverError(w, r, err)
		return
	}
	if _, err := s.startSession(w, r, u.ID, store.SessionActive); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/profile?ok=flash.password_changed")
}
