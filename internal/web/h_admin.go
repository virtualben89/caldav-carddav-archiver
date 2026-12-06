// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// errKey maps store errors to form error keys ("" = unexpected).
func errKey(err error) string {
	switch {
	case errors.Is(err, store.ErrConflict):
		return "form.conflict"
	case errors.Is(err, store.ErrLastAdmin):
		return "users.last_admin"
	case errors.Is(err, store.ErrInUse):
		return "servers.in_use"
	case errors.Is(err, store.ErrInvalid):
		return "accounts.needs_secret"
	}
	return ""
}

var adminView = store.Viewer{Admin: true}

// --- servers ---

type serversData struct {
	Servers []store.Server
	Counts  map[int64]int
}

func (s *Server) adminServers(w http.ResponseWriter, r *http.Request, _ *Auth) {
	srvs, err := s.st.ListServers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	accs, err := s.st.ListAccounts(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := serversData{Servers: srvs, Counts: map[int64]int{}}
	for _, a := range accs {
		d.Counts[a.ServerID]++
	}
	s.render(w, r, http.StatusOK, "admin_servers", s.page(r, "nav.servers", d))
}

type serverFormData struct {
	Server         store.Server
	Accounts       int
	Caps           provider.Capabilities
	APITest        *apiResult   // result of "Test API" / listing
	RemovedChecked bool         // "check for removed accounts" ran
	Removed        []removedRow // archived accounts missing or inactive remotely
}

func (s *Server) adminServerForm(w http.ResponseWriter, r *http.Request, _ *Auth) {
	if r.PathValue("id") != "" {
		s.serverPage(w, r, http.StatusOK, pathID(r), nil)
		return
	}
	s.render(w, r, http.StatusOK, "admin_server", s.page(r, "nav.servers", serverFormData{Server: store.Server{Kind: "generic"}}))
}

func (s *Server) adminServerSave(w http.ResponseWriter, r *http.Request, a *Auth) {
	sv := store.Server{
		ID:            pathID(r),
		Kind:          r.PostFormValue("kind"),
		Name:          strings.TrimSpace(r.PostFormValue("name")),
		BaseURL:       strings.TrimRight(strings.TrimSpace(r.PostFormValue("base_url")), "/"),
		TLSSkipVerify: r.PostFormValue("tls_skip_verify") == "1",
		CAPEM:         strings.TrimSpace(r.PostFormValue("ca_pem")),
		APIURL:        strings.TrimRight(strings.TrimSpace(r.PostFormValue("api_url")), "/"),
	}
	isNew := sv.ID == 0
	if r.PathValue("id") != "" && sv.ID == 0 {
		s.notFound(w, r)
		return
	}
	key := ""
	switch {
	case sv.Kind != "generic" && sv.Kind != "mailcow" && sv.Kind != "stalwart":
		key = "servers.bad_kind"
	case sv.Name == "" || len(sv.Name) > 100:
		key = "servers.bad_name"
	case dav.CheckBaseURL(sv.BaseURL) != nil:
		key = "servers.bad_url"
	case sv.CAPEM != "" && dav.CheckCAPEM([]byte(sv.CAPEM)) != nil:
		key = "servers.bad_ca"
	case sv.APIURL != "" && (dav.CheckBaseURL(sv.APIURL) != nil || len(sv.APIURL) > 2000):
		key = "srv.bad_api_url"
	}
	var err error
	if key == "" {
		if sv.ID == 0 {
			sv.ID, err = s.st.CreateServer(r.Context(), a.User.Actor(), sv)
		} else {
			err = s.st.UpdateServer(r.Context(), a.User.Actor(), sv)
		}
		if key = errKey(err); key == "" && err != nil {
			s.notFoundOr(w, r, err)
			return
		}
	}
	if key != "" {
		p := s.page(r, "nav.servers", serverFormData{Server: sv, Caps: provider.Caps(sv.Kind)})
		p.Error = key
		s.render(w, r, http.StatusUnprocessableEntity, "admin_server", p)
		return
	}
	if isNew { // next: API key / service account on the server page
		redirect(w, r, "/admin/servers/"+itoa(sv.ID)+"?ok=flash.server_created")
		return
	}
	redirect(w, r, "/admin/servers?ok=flash.saved")
}

func (s *Server) adminServerDelete(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	err := s.st.DeleteServer(r.Context(), a.User.Actor(), id)
	switch {
	case errors.Is(err, store.ErrInUse):
		redirect(w, r, "/admin/servers/"+itoa(id)+"?err=flash.server_in_use")
	case err != nil:
		s.notFoundOr(w, r, err)
	default:
		redirect(w, r, "/admin/servers?ok=flash.deleted")
	}
}

// --- accounts ---

func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request, _ *Auth) {
	accs, err := s.st.VisibleAccounts(r.Context(), adminView)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_accounts", s.page(r, "nav.accounts", adminAccountsData{Accounts: accs}))
}

type accountForm struct {
	ServerID     int64
	Email        string
	DisplayName  string
	Username     string
	AuthMode     string
	PrincipalURL string
	Interval     string
}

type accountNewData struct {
	Form    accountForm
	Servers []store.Server
}

func (s *Server) adminAccountNew(w http.ResponseWriter, r *http.Request, _ *Auth) {
	s.renderAccountNew(w, r, http.StatusOK, accountForm{AuthMode: "app_password"}, "")
}

func (s *Server) renderAccountNew(w http.ResponseWriter, r *http.Request, status int, f accountForm, errKey string) {
	srvs, err := s.st.ListServers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := s.page(r, "nav.accounts", accountNewData{Form: f, Servers: srvs})
	p.Error = errKey
	s.render(w, r, status, "admin_account_new", p)
}

var emailRE = regexp.MustCompile(`^[^\s@]+@[^\s@]+$`)

// parseAccountForm validates the editable account fields.
func parseAccountForm(r *http.Request) (accountForm, store.Account, string) {
	f := accountForm{
		Email:        strings.TrimSpace(r.PostFormValue("email")),
		DisplayName:  strings.TrimSpace(r.PostFormValue("display_name")),
		Username:     strings.TrimSpace(r.PostFormValue("username")),
		AuthMode:     r.PostFormValue("auth_mode"),
		PrincipalURL: strings.TrimSpace(r.PostFormValue("principal_url")),
		Interval:     strings.TrimSpace(r.PostFormValue("interval")),
	}
	acc := store.Account{Email: f.Email, DisplayName: f.DisplayName, Username: f.Username, AuthMode: f.AuthMode, PrincipalURL: f.PrincipalURL}
	if acc.Username == "" {
		acc.Username = acc.Email
	}
	switch {
	case !emailRE.MatchString(f.Email) || len(f.Email) > 254:
		return f, acc, "accounts.bad_email"
	case f.AuthMode != "app_password" && f.AuthMode != "service_account":
		return f, acc, "accounts.bad_mode"
	case len(acc.Username) > 254 || len(f.DisplayName) > 200 || len(f.PrincipalURL) > 2000:
		return f, acc, "form.too_long"
	}
	if f.Interval != "" {
		d, err := time.ParseDuration(f.Interval)
		if err != nil || d < time.Minute {
			return f, acc, "accounts.bad_interval"
		}
		acc.SyncInterval = d
	}
	return f, acc, ""
}

func (s *Server) adminAccountCreate(w http.ResponseWriter, r *http.Request, a *Auth) {
	f, acc, key := parseAccountForm(r)
	if ids := formIDs(r, "server_id"); len(ids) == 1 {
		f.ServerID, acc.ServerID = ids[0], ids[0]
	}
	secret := r.PostFormValue("secret")
	if key == "" {
		switch {
		case acc.ServerID == 0:
			key = "accounts.bad_server"
		case (secret == "" && acc.AuthMode != "service_account") || len(secret) > 4096:
			key = "accounts.bad_secret" // empty in service mode = the server's service account
		}
	}
	if key == "" {
		if _, err := s.st.GetServer(r.Context(), acc.ServerID); err != nil {
			key = "accounts.bad_server"
		}
	}
	if key == "" {
		id, err := s.st.CreateAccount(r.Context(), a.User.Actor(), s.opts.Box, acc, secret)
		if key = errKey(err); key == "" {
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
			return
		}
	}
	s.renderAccountNew(w, r, http.StatusUnprocessableEntity, f, key)
}

// syncStatus is the state shown (and polled via htmx) on the account page.
type syncStatus struct {
	AccountID  int64
	Enabled    bool
	Available  bool // scheduler running in this process
	Active     bool // queued or running
	LastSyncAt *time.Time
	LastStatus string
	LastError  string
	Failures   int
	Account    store.AccountView // for the next scheduled sync
}

func (s *Server) syncStatus(ctx context.Context, acc store.AccountView) (syncStatus, error) {
	st := syncStatus{AccountID: acc.ID, Enabled: acc.Enabled, Available: s.opts.Scheduler != nil,
		LastSyncAt: acc.LastSyncAt, LastStatus: acc.LastStatus, LastError: acc.LastError, Failures: acc.Failures, Account: acc}
	if st.Available && s.opts.Scheduler.Active(acc.ID) {
		st.Active = true
		return st, nil
	}
	if s.opts.Syncer != nil {
		running, err := s.opts.Syncer.Running(ctx, acc.ID)
		if err != nil {
			return st, err
		}
		st.Active = running
	}
	return st, nil
}

type accountPageData struct {
	Account  store.AccountView
	Form     accountForm
	Status   syncStatus
	Users    []store.User // non-admin users (admins see every account anyway)
	Assigned []int64
	Runs     []store.RunView
	Tested   bool
	Test     []dav.Collection
	TestErr  string

	CanService       bool // server has a service account (auth mode switch)
	DefaultRetention int  // global default retention days (0 = unlimited)
	Preview          *store.RetentionCounts
	PreviewDays      int // effective days of the preview
	PreviewInput     int // submitted value (0 = default)

	RestoreTested bool                // "Test write access" ran
	RestoreHomes  []restore.HomeCheck // its result per home set
	RestoreErr    string
}

func (s *Server) adminAccount(w http.ResponseWriter, r *http.Request, _ *Auth) {
	s.renderAccount(w, r, http.StatusOK, pathID(r), nil, nil)
}

// renderAccount renders the account page; form (on validation errors) and
// extra (test results) are optional.
func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, id int64, form *accountForm, extra func(*accountPageData, *Page)) {
	ctx := r.Context()
	acc, err := s.st.VisibleAccount(ctx, adminView, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	d := accountPageData{Account: acc, Form: accountForm{
		ServerID: acc.ServerID, Email: acc.Email, DisplayName: acc.DisplayName, Username: acc.Username,
		AuthMode: acc.AuthMode, PrincipalURL: acc.PrincipalURL, Interval: fmtDur(acc.SyncInterval),
	}}
	if form != nil {
		d.Form = *form
	}
	var users []store.User
	if d.Status, err = s.syncStatus(ctx, acc); err == nil {
		if users, err = s.st.ListUsers(ctx); err == nil {
			for _, u := range users {
				if !u.IsAdmin() {
					d.Users = append(d.Users, u)
				}
			}
			if d.Assigned, err = s.st.AccountUserIDs(ctx, id); err == nil {
				d.Runs, err = s.st.RecentRuns(ctx, adminView, id, 10)
			}
			if err == nil {
				var sv store.Server
				if sv, err = s.st.GetServer(ctx, acc.ServerID); err == nil {
					d.CanService = sv.HasServiceAccount()
					d.DefaultRetention, err = s.st.IntSetting(ctx, store.SettingRetentionDays, 0)
				}
			}
		}
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := s.page(r, "nav.accounts", nil)
	if extra != nil {
		extra(&d, p)
	}
	p.Data = d
	s.render(w, r, status, "admin_account", p)
}

func (s *Server) adminAccountUpdate(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	f, acc, key := parseAccountForm(r)
	acc.ID = id
	if key == "" {
		err := s.st.UpdateAccount(r.Context(), a.User.Actor(), acc)
		if key = errKey(err); key == "" {
			if err != nil {
				s.notFoundOr(w, r, err)
				return
			}
			redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
			return
		}
	}
	s.renderAccount(w, r, http.StatusUnprocessableEntity, id, &f, func(_ *accountPageData, p *Page) { p.Error = key })
}

func (s *Server) adminAccountSecret(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	secret := r.PostFormValue("secret")
	if secret == "" || len(secret) > 4096 {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, id, nil, func(_ *accountPageData, p *Page) { p.Error = "accounts.bad_secret" })
		return
	}
	if err := s.st.SetAccountSecret(r.Context(), a.User.Actor(), s.opts.Box, id, secret); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.secret_replaced")
}

func (s *Server) adminAccountEnable(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	enable := strings.HasSuffix(r.URL.Path, "/enable")
	if err := s.st.SetAccountEnabled(r.Context(), a.User.Actor(), id, enable); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
}

// adminAccountTest runs discovery only and shows the collections found.
func (s *Server) adminAccountTest(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	id := pathID(r)
	acc, err := s.st.GetAccount(ctx, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	srv, err := s.st.GetServer(ctx, acc.ServerID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var cols []dav.Collection
	c, err := s.opts.Syncer.Client(acc, srv)
	if err == nil {
		tctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		cols, err = c.Discover(tctx, acc.PrincipalURL)
		cancel()
	}
	testErr := ""
	if err != nil {
		testErr = err.Error() // DAV errors carry method, path and status only, never credentials
	}
	s.audit(ctx, a.User.Actor(), "account.test", "account", itoa(id), map[string]any{"ok": err == nil, "collections": len(cols)})
	s.renderAccount(w, r, http.StatusOK, id, nil, func(d *accountPageData, _ *Page) {
		d.Tested, d.Test, d.TestErr = true, cols, testErr
	})
}

func (s *Server) adminAccountSync(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	id := pathID(r)
	acc, err := s.st.VisibleAccount(ctx, adminView, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	st, err := s.syncStatus(ctx, acc)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	flash := "ok=flash.sync_queued"
	switch {
	case !st.Available:
		flash = "err=flash.sync_unavailable"
	case !acc.Enabled:
		flash = "err=flash.sync_disabled"
	case st.Active || !s.opts.Scheduler.Trigger(id):
		flash = "err=flash.sync_running"
	default:
		st.Active = true
		s.audit(ctx, a.User.Actor(), "sync.trigger", "account", itoa(id), nil)
	}
	if r.Header.Get("HX-Request") != "" {
		p := s.page(r, "nav.accounts", accountPageData{Status: st})
		if strings.HasPrefix(flash, "err=") {
			p.FlashErr = p.T(strings.TrimPrefix(flash, "err="))
		}
		s.renderFragment(w, r, "admin_account", "sync_status", p)
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?"+flash)
}

// adminAccountStatus is the htmx polling endpoint for the sync status box.
func (s *Server) adminAccountStatus(w http.ResponseWriter, r *http.Request, _ *Auth) {
	acc, err := s.st.VisibleAccount(r.Context(), adminView, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	st, err := s.syncStatus(r.Context(), acc)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "admin_account", "sync_status", s.page(r, "nav.accounts", accountPageData{Status: st}))
}

func (s *Server) adminAccountAccess(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	if err := s.st.SetAccountUsers(r.Context(), a.User.Actor(), id, formIDs(r, "user_id")); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
}

// --- users ---

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request, _ *Auth) {
	users, err := s.st.ListUsers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_users", s.page(r, "nav.users", users))
}

type userFormData struct {
	User     store.User
	Self     bool
	Accounts []store.AccountView
	Assigned []int64
}

// parseUserForm reads the profile fields shared by create and edit.
func parseUserForm(r *http.Request, u *store.User) string {
	u.DisplayName = strings.TrimSpace(r.PostFormValue("display_name"))
	u.Email = strings.TrimSpace(r.PostFormValue("email"))
	u.Role = r.PostFormValue("role")
	u.Language = r.PostFormValue("language")
	switch {
	case u.Role != store.RoleAdmin && u.Role != store.RoleUser:
		return "users.bad_role"
	case u.Email != "" && (!emailRE.MatchString(u.Email) || len(u.Email) > 254):
		return "accounts.bad_email"
	case u.Language != "" && !validLang(u.Language):
		return "users.bad_language"
	case len(u.DisplayName) > 200:
		return "form.too_long"
	}
	return ""
}

func (s *Server) adminUserNew(w http.ResponseWriter, r *http.Request, _ *Auth) {
	s.render(w, r, http.StatusOK, "admin_user_new", s.page(r, "nav.users", userFormData{User: store.User{Role: store.RoleUser}}))
}

func (s *Server) adminUserCreate(w http.ResponseWriter, r *http.Request, a *Auth) {
	u := store.User{Username: strings.TrimSpace(r.PostFormValue("username")), MustChangePassword: true}
	key := parseUserForm(r, &u)
	pw := r.PostFormValue("password")
	switch {
	case key != "":
	case !store.ValidUsername(u.Username):
		key = "users.bad_username"
	case auth.ValidatePassword(pw) != nil:
		key = "password.policy"
	}
	if key == "" {
		h, err := auth.HashPassword(pw)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		u.PasswordHash = h
		id, err := s.st.CreateUser(r.Context(), a.User.Actor(), u)
		if key = errKey(err); key == "" {
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			redirect(w, r, "/admin/users/"+itoa(id)+"?ok=flash.user_created")
			return
		}
	}
	p := s.page(r, "nav.users", userFormData{User: u})
	p.Error = key
	s.render(w, r, http.StatusUnprocessableEntity, "admin_user_new", p)
}

func (s *Server) adminUser(w http.ResponseWriter, r *http.Request, a *Auth) {
	s.renderUser(w, r, a, http.StatusOK, nil, "")
}

func (s *Server) renderUser(w http.ResponseWriter, r *http.Request, a *Auth, status int, form *store.User, errKey string) {
	ctx := r.Context()
	u, err := s.st.GetUser(ctx, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	if form != nil {
		u.DisplayName, u.Email, u.Role, u.Language = form.DisplayName, form.Email, form.Role, form.Language
	}
	d := userFormData{User: u, Self: u.ID == a.User.ID}
	if d.Accounts, err = s.st.VisibleAccounts(ctx, adminView); err == nil {
		d.Assigned, err = s.st.UserAccountIDs(ctx, u.ID)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := s.page(r, "nav.users", d)
	p.Error = errKey
	s.render(w, r, status, "admin_user", p)
}

func (s *Server) adminUserUpdate(w http.ResponseWriter, r *http.Request, a *Auth) {
	u := store.User{ID: pathID(r)}
	key := parseUserForm(r, &u)
	if key == "" {
		err := s.st.UpdateUser(r.Context(), a.User.Actor(), u)
		if key = errKey(err); key == "" {
			if err != nil {
				s.notFoundOr(w, r, err)
				return
			}
			redirect(w, r, "/admin/users/"+itoa(u.ID)+"?ok=flash.saved")
			return
		}
	}
	s.renderUser(w, r, a, http.StatusUnprocessableEntity, &u, key)
}

func (s *Server) adminUserPassword(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	pw := r.PostFormValue("password")
	if auth.ValidatePassword(pw) != nil {
		s.renderUser(w, r, a, http.StatusUnprocessableEntity, nil, "password.policy")
		return
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Temporary password: must be changed at next login; all sessions revoked.
	if err := s.st.SetPassword(r.Context(), a.User.Actor(), "user.password_reset", id, h, true, nil); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	if id == a.User.ID {
		redirect(w, r, "/login")
		return
	}
	redirect(w, r, "/admin/users/"+itoa(id)+"?ok=flash.password_reset")
}

func (s *Server) adminUserDisable(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	disable := strings.HasSuffix(r.URL.Path, "/disable")
	if disable && id == a.User.ID {
		redirect(w, r, "/admin/users/"+itoa(id)+"?err=flash.not_self")
		return
	}
	err := s.st.SetUserDisabled(r.Context(), a.User.Actor(), id, disable)
	switch {
	case errors.Is(err, store.ErrLastAdmin):
		redirect(w, r, "/admin/users/"+itoa(id)+"?err=flash.last_admin")
	case err != nil:
		s.notFoundOr(w, r, err)
	default:
		redirect(w, r, "/admin/users/"+itoa(id)+"?ok=flash.saved")
	}
}

func (s *Server) adminUserReset2FA(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	if err := s.st.DisableTOTP(r.Context(), a.User.Actor(), "user.2fa_reset", id); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	// The user must log in again (and re-enroll if 2FA is required for them).
	keep := []byte(nil)
	if id == a.User.ID {
		keep = a.Session.ID
	}
	if err := s.st.RevokeSessions(r.Context(), id, keep); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/users/"+itoa(id)+"?ok=flash.2fa_reset")
}

func (s *Server) adminUserDelete(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	if id == a.User.ID {
		redirect(w, r, "/admin/users/"+itoa(id)+"?err=flash.not_self")
		return
	}
	err := s.st.DeleteUser(r.Context(), a.User.Actor(), id)
	switch {
	case errors.Is(err, store.ErrLastAdmin):
		redirect(w, r, "/admin/users/"+itoa(id)+"?err=flash.last_admin")
	case err != nil:
		s.notFoundOr(w, r, err)
	default:
		redirect(w, r, "/admin/users?ok=flash.deleted")
	}
}

func (s *Server) adminUserAccess(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	if err := s.st.SetUserAccounts(r.Context(), a.User.Actor(), id, formIDs(r, "account_id")); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/users/"+itoa(id)+"?ok=flash.saved")
}

// --- settings ---

type settingsData struct {
	RetentionDays  int // global default, 0 = unlimited
	AuditRetention int // 0 = unlimited
	Require2FA     bool
	SyncInterval   time.Duration
	Instance       string
	IdleTimeout    time.Duration
	MaxAge         time.Duration
	Scheduler      bool
}

func (s *Server) adminSettings(w http.ResponseWriter, r *http.Request, _ *Auth) {
	ctx := r.Context()
	req, err := s.st.BoolSetting(ctx, store.SettingRequire2FA)
	var ret, aud int
	if err == nil {
		if ret, err = s.st.IntSetting(ctx, store.SettingRetentionDays, 0); err == nil {
			aud, err = s.st.IntSetting(ctx, store.SettingAuditRetention, 0)
		}
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_settings", s.page(r, "nav.settings", settingsData{
		RetentionDays: ret, AuditRetention: aud, Require2FA: req, SyncInterval: s.opts.SyncInterval, Instance: s.opts.InstanceName,
		IdleTimeout: s.opts.IdleTimeout, MaxAge: s.opts.MaxAge, Scheduler: s.opts.Scheduler != nil,
	}))
}

func (s *Server) adminSettingsSave(w http.ResponseWriter, r *http.Request, a *Auth) {
	ret, ok1 := parseDays(r.PostFormValue("retention_days"))
	aud, ok2 := parseDays(r.PostFormValue("audit_retention_days"))
	if !ok1 || !ok2 {
		redirect(w, r, "/admin/settings?err=flash.bad_days")
		return
	}
	days := func(n int) any {
		if n == 0 {
			return nil // unlimited: setting removed
		}
		return n
	}
	if err := s.st.SetSettings(r.Context(), a.User.Actor(), map[string]any{
		store.SettingRequire2FA:    r.PostFormValue("require_2fa") == "1",
		store.SettingRetentionDays: days(ret), store.SettingAuditRetention: days(aud)}); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/settings?ok=flash.saved")
}
