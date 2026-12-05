// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// apiResult is the outcome of an API test or listing shown in the UI.
type apiResult struct {
	OK      bool
	Count   int
	ErrKind string // provider.ErrKind
	Msg     string // technical detail (never secrets)
}

func apiErr(err error) *apiResult {
	return &apiResult{ErrKind: string(provider.KindOf(err)), Msg: err.Error()}
}

// providerFor builds the provider client of a server (decrypting its key).
func (s *Server) providerFor(sv store.Server) (provider.Provider, error) {
	key, err := sv.APIKey(s.opts.Box)
	if err != nil {
		return nil, err
	}
	return provider.New(provider.Config{Kind: sv.Kind, BaseURL: sv.BaseURL, APIURL: sv.APIURL, APIKey: key,
		TLSSkipVerify: sv.TLSSkipVerify, CAPEM: sv.CAPEM, UserAgent: "caldav-carddav-archiver/" + s.opts.Version})
}

// listRemote lists a server's accounts, records the check and audits it.
func (s *Server) listRemote(ctx context.Context, actor string, sv store.Server) ([]provider.RemoteAccount, *apiResult) {
	var accs []provider.RemoteAccount
	p, err := s.providerFor(sv)
	if err == nil {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		accs, err = p.ListAccounts(lctx)
		cancel()
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if rerr := s.st.RecordAPICheck(context.WithoutCancel(ctx), sv.ID, msg); rerr != nil {
		s.opts.Logger.Error("recording API check failed", "server", sv.ID, "err", rerr)
	}
	s.audit(ctx, actor, "provider.list", "server", itoa(sv.ID), map[string]any{"ok": err == nil, "accounts": len(accs), "error_kind": provider.KindOf(err)})
	if err != nil {
		return nil, apiErr(err)
	}
	return accs, &apiResult{OK: true, Count: len(accs)}
}

// --- server page: API key, service account, test, discover, removed ---

type removedRow struct {
	store.ServerAccount
	Reason string // missing or inactive
}

func (s *Server) serverPage(w http.ResponseWriter, r *http.Request, status int, id int64, edit func(*serverFormData, *Page)) {
	sv, err := s.st.GetServer(r.Context(), id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	accs, err := s.st.ServerAccounts(r.Context(), id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := serverFormData{Server: sv, Accounts: len(accs), Caps: provider.Caps(sv.Kind)}
	p := s.page(r, "nav.servers", nil)
	if edit != nil {
		edit(&d, p)
	}
	p.Data = d
	s.render(w, r, status, "admin_server", p)
}

func (s *Server) adminServerAPIKey(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	key := strings.TrimSpace(r.PostFormValue("api_key"))
	if r.PostFormValue("clear") == "" && (key == "" || len(key) > 4096) {
		s.serverPage(w, r, http.StatusUnprocessableEntity, id, func(_ *serverFormData, p *Page) { p.Error = "srv.bad_api_key" })
		return
	}
	if r.PostFormValue("clear") != "" {
		key = ""
	}
	if err := s.st.SetServerAPIKey(r.Context(), a.User.Actor(), s.opts.Box, id, key); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/servers/"+itoa(id)+"?ok=flash.saved")
}

func (s *Server) adminServerServiceAccount(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	user := strings.TrimSpace(r.PostFormValue("service_username"))
	secret := r.PostFormValue("service_secret")
	if r.PostFormValue("clear") != "" {
		user, secret = "", ""
	} else if user == "" || len(user) > 254 || strings.ContainsAny(user, "%:") || secret == "" || len(secret) > 4096 {
		s.serverPage(w, r, http.StatusUnprocessableEntity, id, func(_ *serverFormData, p *Page) { p.Error = "srv.bad_service" })
		return
	}
	err := s.st.SetServerServiceAccount(r.Context(), a.User.Actor(), s.opts.Box, id, user, secret)
	if errors.Is(err, store.ErrInUse) {
		redirect(w, r, "/admin/servers/"+itoa(id)+"?err=flash.service_in_use")
		return
	}
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/servers/"+itoa(id)+"?ok=flash.saved")
}

func (s *Server) adminServerTestAPI(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	sv, err := s.st.GetServer(r.Context(), id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	_, res := s.listRemote(r.Context(), a.User.Actor(), sv)
	s.serverPage(w, r, http.StatusOK, id, func(d *serverFormData, _ *Page) { d.APITest = res })
}

// adminServerRemoved lists archived accounts that no longer exist (or are
// inactive) on the provider. Informational only.
func (s *Server) adminServerRemoved(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	id := pathID(r)
	sv, err := s.st.GetServer(ctx, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	remote, res := s.listRemote(ctx, a.User.Actor(), sv)
	var rows []removedRow
	if res.OK {
		accs, err := s.st.ServerAccounts(ctx, id)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		byEmail := map[string]provider.RemoteAccount{}
		for _, ra := range remote {
			byEmail[strings.ToLower(ra.Email)] = ra
		}
		for _, acc := range accs {
			ra, ok := byEmail[strings.ToLower(acc.Email)]
			switch {
			case !ok:
				rows = append(rows, removedRow{acc, "missing"})
			case !ra.Active:
				rows = append(rows, removedRow{acc, "inactive"})
			}
		}
	}
	s.serverPage(w, r, http.StatusOK, id, func(d *serverFormData, _ *Page) {
		d.APITest, d.RemovedChecked, d.Removed = res, res.OK, rows
	})
}

// --- wizard ---

type importServer struct {
	store.Server
	Caps provider.Capabilities
}

type importStartData struct {
	Servers  []importServer
	ServerID int64
	Result   *apiResult
}

func (s *Server) importStart(w http.ResponseWriter, r *http.Request, _ *Auth) {
	sel, _ := strconv.ParseInt(r.URL.Query().Get("server"), 10, 64)
	s.renderImportStart(w, r, http.StatusOK, sel, nil)
}

func (s *Server) renderImportStart(w http.ResponseWriter, r *http.Request, status int, sel int64, res *apiResult) {
	srvs, err := s.st.ListServers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := importStartData{ServerID: sel, Result: res}
	for _, sv := range srvs {
		d.Servers = append(d.Servers, importServer{sv, provider.Caps(sv.Kind)})
	}
	s.render(w, r, status, "import_start", s.page(r, "import.title", d))
}

// importCreate lists the server's accounts and starts a wizard (also used
// by "discover new accounts" on the server page).
func (s *Server) importCreate(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	show := "new"
	if id == 0 {
		id, _ = strconv.ParseInt(r.PostFormValue("server_id"), 10, 64)
		show = "all"
	}
	sv, err := s.st.GetServer(r.Context(), id)
	if err != nil {
		s.renderImportStart(w, r, http.StatusUnprocessableEntity, 0, &apiResult{ErrKind: "no_server"})
		return
	}
	remote, res := s.listRemote(r.Context(), a.User.Actor(), sv)
	if !res.OK {
		s.renderImportStart(w, r, http.StatusBadGateway, id, res)
		return
	}
	wid, err := s.st.CreateWizard(r.Context(), a.Session.ID, id, remote)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/import/"+itoa(wid)+"/accounts?show="+show)
}

// wizard loads the wizard of this session; an expired one sends the admin
// back to step 1.
func (s *Server) wizard(w http.ResponseWriter, r *http.Request, a *Auth) (store.Wizard, store.Server, bool) {
	wz, err := s.st.GetWizard(r.Context(), a.Session.ID, pathID(r))
	if errors.Is(err, store.ErrNotFound) {
		redirect(w, r, "/admin/import?err=flash.wizard_expired")
		return wz, store.Server{}, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return wz, store.Server{}, false
	}
	sv, err := s.st.GetServer(r.Context(), wz.ServerID)
	if err != nil {
		s.serverError(w, r, err)
		return wz, sv, false
	}
	return wz, sv, true
}

// Step numbers for the wizard progress indicator.
func (importStartData) Step() int    { return 1 }
func (importAccountsData) Step() int { return 2 }
func (importAuthData) Step() int     { return 3 }
func (importDoneData) Step() int     { return 4 }

const importPageSize = 50

type wizardRow struct {
	provider.RemoteAccount
	Key       string
	AccountID int64 // already archived
	Selected  bool
}

type importAccountsData struct {
	WizardID int64
	Server   store.Server
	Rows     []wizardRow
	Domains  []string
	Q        string
	Domain   string
	Show     string // all, new, active, inactive
	Page     int
	Pages    int
	Matching int
	Selected int
	Remote   int
	Archived int
	Max      int
}

// filterRows applies the step-2 filters; rows hold archive state.
func filterRows(wz store.Wizard, archived map[string]int64, q, domain, show string) []wizardRow {
	sel := map[string]bool{}
	for _, k := range wz.Selected {
		sel[k] = true
	}
	q = strings.ToLower(q)
	var out []wizardRow
	for _, ra := range wz.Remote {
		k := strings.ToLower(ra.Email)
		row := wizardRow{RemoteAccount: ra, Key: k, AccountID: archived[k], Selected: sel[k]}
		switch {
		case q != "" && !strings.Contains(k, q) && !strings.Contains(strings.ToLower(ra.Name), q):
		case domain != "" && ra.Domain != domain:
		case show == "new" && row.AccountID != 0:
		case show == "active" && !ra.Active:
		case show == "inactive" && ra.Active:
		default:
			out = append(out, row)
		}
	}
	return out
}

func (s *Server) archivedByEmail(ctx context.Context, serverID int64) (map[string]int64, error) {
	accs, err := s.st.ServerAccounts(ctx, serverID)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	for _, a := range accs {
		m[strings.ToLower(a.Email)] = a.ID
	}
	return m, nil
}

func wizardFilters(v url.Values) (q, domain, show string, page int) {
	q = strings.TrimSpace(v.Get("q"))
	if len(q) > 200 {
		q = q[:200]
	}
	domain = v.Get("domain")
	show = v.Get("show")
	if show != "new" && show != "active" && show != "inactive" {
		show = "all"
	}
	page, _ = strconv.Atoi(v.Get("page"))
	return q, domain, show, max(page, 1)
}

func (s *Server) importAccounts(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, sv, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	archived, err := s.archivedByEmail(r.Context(), sv.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	q, domain, show, page := wizardFilters(r.URL.Query())
	rows := filterRows(wz, archived, q, domain, show)
	d := importAccountsData{WizardID: wz.ID, Server: sv, Q: q, Domain: domain, Show: show, Matching: len(rows),
		Selected: len(wz.Selected), Remote: len(wz.Remote), Max: importer.MaxBatch}
	d.Pages = max(1, (len(rows)+importPageSize-1)/importPageSize)
	d.Page = min(page, d.Pages)
	d.Rows = rows[(d.Page-1)*importPageSize : min(len(rows), d.Page*importPageSize)]
	seen := map[string]bool{}
	for _, ra := range wz.Remote {
		if !seen[ra.Domain] {
			seen[ra.Domain] = true
			d.Domains = append(d.Domains, ra.Domain)
		}
		if archived[strings.ToLower(ra.Email)] != 0 {
			d.Archived++
		}
	}
	slices.Sort(d.Domains)
	s.render(w, r, http.StatusOK, "import_accounts", s.page(r, "import.title", d))
}

// importAccountsPost saves the checkboxes of the shown page and applies the
// pressed button (paging, bulk selection, continue). Archived accounts are
// never selectable.
func (s *Server) importAccountsPost(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, sv, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	archived, err := s.archivedByEmail(r.Context(), sv.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	known := map[string]bool{}
	for _, ra := range wz.Remote {
		if k := strings.ToLower(ra.Email); archived[k] == 0 {
			known[k] = true
		}
	}
	sel := map[string]bool{}
	for _, k := range wz.Selected {
		sel[k] = true
	}
	for _, k := range r.PostForm["shown"] {
		delete(sel, k)
	}
	for _, k := range r.PostForm["sel"] {
		if known[k] {
			sel[k] = true
		}
	}
	q, domain, show, page := wizardFilters(r.PostForm)
	switch r.PostFormValue("action") {
	case "page_all":
		for _, k := range r.PostForm["shown"] {
			if known[k] {
				sel[k] = true
			}
		}
	case "page_none":
		for _, k := range r.PostForm["shown"] {
			delete(sel, k)
		}
	case "all_matching":
		for _, row := range filterRows(wz, archived, q, domain, show) {
			if known[row.Key] {
				sel[row.Key] = true
			}
		}
	case "none":
		clear(sel)
	case "prev":
		page--
	case "next":
		page++
	case "filter":
		page = 1
	}
	keys := make([]string, 0, len(sel))
	for _, ra := range wz.Remote { // keep the provider's order
		if k := strings.ToLower(ra.Email); sel[k] {
			keys = append(keys, k)
		}
	}
	if err := s.st.SetWizardSelection(r.Context(), a.Session.ID, wz.ID, keys); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	base := "/admin/import/" + itoa(wz.ID)
	if r.PostFormValue("action") == "continue" {
		switch {
		case len(keys) == 0:
			redirect(w, r, base+"/accounts?err=flash.import_none_selected&"+filterQuery(q, domain, show, page))
		case len(keys) > importer.MaxBatch:
			redirect(w, r, base+"/accounts?err=flash.import_too_many&"+filterQuery(q, domain, show, page))
		default:
			redirect(w, r, base+"/auth")
		}
		return
	}
	redirect(w, r, base+"/accounts?"+filterQuery(q, domain, show, page))
}

func filterQuery(q, domain, show string, page int) string {
	v := url.Values{"show": {show}, "page": {strconv.Itoa(max(page, 1))}}
	if q != "" {
		v.Set("q", q)
	}
	if domain != "" {
		v.Set("domain", domain)
	}
	return v.Encode()
}

type importAuthData struct {
	WizardID      int64
	Server        store.Server
	Accounts      []provider.RemoteAccount
	CanService    bool
	Mode          string
	Interval      string
	Users         []store.User
	UserIDs       []int64
	DisableFailed bool
}

// selectedAccounts returns the selected remote accounts not yet archived.
func (s *Server) selectedAccounts(ctx context.Context, wz store.Wizard) ([]provider.RemoteAccount, error) {
	archived, err := s.archivedByEmail(ctx, wz.ServerID)
	if err != nil {
		return nil, err
	}
	sel := map[string]bool{}
	for _, k := range wz.Selected {
		sel[k] = true
	}
	var out []provider.RemoteAccount
	for _, ra := range wz.Remote {
		if k := strings.ToLower(ra.Email); sel[k] && archived[k] == 0 {
			out = append(out, ra)
		}
	}
	return out, nil
}

func (s *Server) importAuth(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, sv, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	d := importAuthData{WizardID: wz.ID, Server: sv, CanService: provider.Caps(sv.Kind).ServiceAccount && sv.HasServiceAccount(),
		DisableFailed: true}
	d.Mode = importer.ModeAppPassword
	if d.CanService {
		d.Mode = importer.ModeServiceAccount
	}
	s.renderImportAuth(w, r, http.StatusOK, wz, d, "")
}

func (s *Server) renderImportAuth(w http.ResponseWriter, r *http.Request, status int, wz store.Wizard, d importAuthData, errKey string) {
	var err error
	if d.Accounts, err = s.selectedAccounts(r.Context(), wz); err == nil {
		var users []store.User
		if users, err = s.st.ListUsers(r.Context()); err == nil {
			for _, u := range users {
				if !u.IsAdmin() && !u.Disabled {
					d.Users = append(d.Users, u)
				}
			}
		}
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(d.Accounts) == 0 && errKey == "" {
		redirect(w, r, "/admin/import/"+itoa(wz.ID)+"/accounts?err=flash.import_none_selected")
		return
	}
	p := s.page(r, "import.title", d)
	p.Error = errKey
	s.render(w, r, status, "import_auth", p)
}

func (s *Server) importAuthPost(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, sv, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	d := importAuthData{WizardID: wz.ID, Server: sv, CanService: provider.Caps(sv.Kind).ServiceAccount && sv.HasServiceAccount(),
		Mode: r.PostFormValue("auth_mode"), Interval: strings.TrimSpace(r.PostFormValue("interval")),
		UserIDs: formIDs(r, "user_id"), DisableFailed: r.PostFormValue("disable_failed") == "1"}
	accs, err := s.selectedAccounts(r.Context(), wz)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	req := importer.Request{Server: sv, Accounts: accs, Mode: d.Mode, UserIDs: d.UserIDs, DisableFailed: d.DisableFailed,
		Actor: a.User.Actor(), Passwords: map[string]string{}}
	key := ""
	switch {
	case d.Mode != importer.ModeAppPassword && d.Mode != importer.ModeServiceAccount:
		key = "accounts.bad_mode"
	case d.Mode == importer.ModeServiceAccount && !d.CanService:
		key = "import.no_service"
	case len(accs) == 0:
		key = "flash.import_none_selected"
	}
	if d.Interval != "" && key == "" {
		iv, perr := time.ParseDuration(d.Interval)
		if perr != nil || iv < time.Minute {
			key = "accounts.bad_interval"
		}
		req.Interval = iv
	}
	if d.Mode == importer.ModeAppPassword {
		for _, ra := range accs {
			pw := r.PostFormValue("pw:" + strings.ToLower(ra.Email))
			if len(pw) > 4096 {
				key = "accounts.bad_secret"
			}
			if pw != "" {
				req.Passwords[strings.ToLower(ra.Email)] = pw
			}
		}
		if len(req.Passwords) == 0 && key == "" {
			key = "import.no_passwords"
		}
	}
	if key != "" { // passwords are never echoed back into the form
		s.renderImportAuth(w, r, http.StatusUnprocessableEntity, wz, d, key)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	res, err := importer.Run(r.Context(), s.st, s.opts.Box, s.opts.Syncer.Client, req)
	clear(req.Passwords)
	if err != nil && res == nil {
		s.serverError(w, r, err)
		return
	}
	if err != nil {
		s.opts.Logger.Error("import incomplete", "wizard", wz.ID, "err", err)
	}
	if err := s.st.SetWizardResults(r.Context(), a.Session.ID, wz.ID, res); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/import/"+itoa(wz.ID)+"/done")
}

type importDoneData struct {
	WizardID int64
	Server   store.Server
	Results  []importer.Result
	Counts   map[string]int
	CanSync  bool
}

func (s *Server) importDone(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, sv, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	d := importDoneData{WizardID: wz.ID, Server: sv, Counts: map[string]int{}, CanSync: s.opts.Scheduler != nil}
	if len(wz.Results) == 0 || json.Unmarshal(wz.Results, &d.Results) != nil {
		redirect(w, r, "/admin/import/"+itoa(wz.ID)+"/auth")
		return
	}
	for _, res := range d.Results {
		d.Counts[res.Status]++
	}
	s.render(w, r, http.StatusOK, "import_done", s.page(r, "import.title", d))
}

// importSync queues a sync for every enabled account created by this run.
func (s *Server) importSync(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, _, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	base := "/admin/import/" + itoa(wz.ID) + "/done"
	if s.opts.Scheduler == nil {
		redirect(w, r, base+"?err=flash.sync_unavailable")
		return
	}
	var results []importer.Result
	_ = json.Unmarshal(wz.Results, &results)
	var queued []int64
	for _, res := range results {
		if res.AccountID == 0 {
			continue
		}
		acc, err := s.st.GetAccount(r.Context(), res.AccountID)
		if err == nil && acc.Enabled && s.opts.Scheduler.Trigger(acc.ID) {
			queued = append(queued, acc.ID)
		}
	}
	s.audit(r.Context(), a.User.Actor(), "sync.trigger", "import", itoa(wz.ID), map[string]any{"account_ids": queued})
	redirect(w, r, base+"?ok=flash.sync_queued")
}
