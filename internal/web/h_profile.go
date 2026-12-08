// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"bytes"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

type profileData struct {
	Sessions    []store.Session
	CurrentID   []byte
	CodesLeft   int
	Required2FA bool
	Security    []store.AuditEntry // own security events
}

// IsCurrent reports whether x is the viewing session.
func (d profileData) IsCurrent(x store.Session) bool { return bytes.Equal(x.ID, d.CurrentID) }

func (s *Server) profile(w http.ResponseWriter, r *http.Request, a *Auth) {
	s.renderProfile(w, r, a, http.StatusOK, "")
}

func (s *Server) renderProfile(w http.ResponseWriter, r *http.Request, a *Auth, status int, errKey string) {
	ctx := r.Context()
	d := profileData{CurrentID: a.Session.ID}
	var err error
	if d.Sessions, err = s.st.ListSessions(ctx, a.User.ID); err == nil {
		if d.CodesLeft, err = s.st.RecoveryCodesLeft(ctx, a.User.ID); err == nil {
			if d.Required2FA, err = s.needs2FA(ctx, &a.User); err == nil {
				d.Security, err = s.st.SecurityEvents(ctx, a.User.ID, 20)
			}
		}
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := s.page(r, "nav.profile", d)
	p.Error = errKey
	s.render(w, r, status, "profile", p)
}

func (s *Server) profileLanguage(w http.ResponseWriter, r *http.Request, a *Auth) {
	l := r.PostFormValue("language")
	if l != "" && !validLang(l) {
		s.errorPage(w, r, http.StatusBadRequest)
		return
	}
	if err := s.st.SetLanguage(r.Context(), a.User.Actor(), a.User.ID, l); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/profile?ok=flash.saved")
}

// checkPassword verifies the current password for sensitive profile
// actions, throttled per user.
func (s *Server) checkPassword(r *http.Request, a *Auth, pw string) bool {
	key := "pw:" + itoa(a.User.ID)
	if len(pw) > 4*auth.MaxPasswordLen || s.blocked(r.Context(), key) {
		return false
	}
	if ok, _ := auth.VerifyPassword(a.User.PasswordHash, pw); !ok {
		s.fail(r.Context(), key)
		return false
	}
	return true
}

func (s *Server) profileDisable2FA(w http.ResponseWriter, r *http.Request, a *Auth) {
	need, err := s.needs2FA(r.Context(), &a.User)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if need {
		s.renderProfile(w, r, a, http.StatusForbidden, "profile.2fa_required")
		return
	}
	if !s.checkPassword(r, a, r.PostFormValue("password")) {
		s.renderProfile(w, r, a, http.StatusUnprocessableEntity, "password.wrong_current")
		return
	}
	if err := s.st.DisableTOTP(r.Context(), a.User.Actor(), "user.2fa_disable", a.User.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/profile?ok=flash.2fa_disabled")
}

func (s *Server) profileRecoveryCodes(w http.ResponseWriter, r *http.Request, a *Auth) {
	if !a.User.TOTPEnabled {
		s.errorPage(w, r, http.StatusBadRequest)
		return
	}
	if !s.checkPassword(r, a, r.PostFormValue("password")) {
		s.renderProfile(w, r, a, http.StatusUnprocessableEntity, "password.wrong_current")
		return
	}
	codes, hashes, err := newRecoveryCodes()
	if err == nil {
		err = s.st.ReplaceRecoveryCodes(r.Context(), a.User.Actor(), a.User.ID, hashes)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderCodes(w, r, a, a.Session.CSRF, codes)
}

func (s *Server) profileRevokeSession(w http.ResponseWriter, r *http.Request, a *Auth) {
	id, err := hex.DecodeString(r.PostFormValue("id"))
	if err != nil || len(id) != 32 {
		s.errorPage(w, r, http.StatusBadRequest)
		return
	}
	// Scoped to the user's own sessions: a foreign id is simply not found.
	err = s.st.DeleteUserSession(r.Context(), a.User.Actor(), a.User.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if bytes.Equal(id, a.Session.ID) {
		s.clearCookie(w)
		redirect(w, r, "/login")
		return
	}
	redirect(w, r, "/profile?ok=flash.session_revoked")
}
