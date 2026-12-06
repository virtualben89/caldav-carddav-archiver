// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

// --- withheld deletions (safety guard overrides) ---

type guardRow struct {
	store.Guard
	Items []store.GuardItem
}

func (s *Server) adminGuards(w http.ResponseWriter, r *http.Request, _ *Auth) {
	gs, err := s.st.Guards(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rows := make([]guardRow, 0, len(gs))
	for _, g := range gs {
		items, err := s.st.GuardItems(r.Context(), g.CollectionID, 100)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		rows = append(rows, guardRow{g, items})
	}
	s.render(w, r, http.StatusOK, "admin_guards", s.page(r, "guards.title", rows))
}

func (s *Server) adminGuardAction(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	var err error
	if strings.HasSuffix(r.URL.Path, "/apply") {
		err = s.st.ApproveGuard(r.Context(), a.User.Actor(), id)
	} else {
		err = s.st.KeepGuard(r.Context(), a.User.Actor(), id)
	}
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/apply") {
		redirect(w, r, "/admin/guards?ok=flash.guard_approved")
		return
	}
	redirect(w, r, "/admin/guards?ok=flash.guard_kept")
}

// --- account: retention, purge, auth mode, retest ---

func parseDays(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= 36500
}

// adminAccountRetention saves the account's retention period. A shorter
// period than before (or the first one) is only saved after the preview of
// what would be deleted was confirmed.
func (s *Server) adminAccountRetention(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	id := pathID(r)
	acc, err := s.st.GetAccount(ctx, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	days, ok := parseDays(r.PostFormValue("days"))
	if !ok {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, id, nil, func(_ *accountPageData, p *Page) { p.Error = "retention.bad_days" })
		return
	}
	def, err := s.st.IntSetting(ctx, store.SettingRetentionDays, 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	eff := func(d int) int { // 0 = unlimited
		if d == 0 {
			return def
		}
		return d
	}
	newEff, oldEff := eff(days), eff(acc.RetentionDays)
	shorter := newEff > 0 && (oldEff == 0 || newEff < oldEff)
	if shorter && r.PostFormValue("confirm") != "1" {
		prev, err := s.st.RetentionPreview(ctx, id, newEff)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.renderAccount(w, r, http.StatusOK, id, nil, func(d *accountPageData, _ *Page) {
			d.Preview, d.PreviewDays, d.PreviewInput = &prev, newEff, days
		})
		return
	}
	if err := s.st.SetAccountRetention(ctx, a.User.Actor(), id, days); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
}

// adminAccountRetentionRun applies the effective retention now (instead of
// waiting for the daily job).
func (s *Server) adminAccountRetentionRun(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	id := pathID(r)
	acc, err := s.st.GetAccount(ctx, id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	days := acc.RetentionDays
	if days == 0 {
		if days, err = s.st.IntSetting(ctx, store.SettingRetentionDays, 0); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if days <= 0 {
		redirect(w, r, "/admin/accounts/"+itoa(id)+"?err=flash.retention_unlimited")
		return
	}
	res, err := s.st.ApplyRetention(ctx, a.User.Actor(), id, days, 0)
	if errors.Is(err, store.ErrBusy) {
		redirect(w, r, "/admin/accounts/"+itoa(id)+"?err=flash.sync_running")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	metrics.RetentionDel.Add(float64(res.Versions+res.ItemVers), "versions")
	metrics.RetentionDel.Add(float64(res.Items), "items")
	if res.Versions+res.Items > 0 {
		if _, err := s.st.Emit(ctx, store.Event{Kind: store.EvRetention, Severity: "info", Params: map[string]any{
			"account_id": id, "email": acc.Email, "days": days, "versions": res.Versions + res.ItemVers, "items": res.Items}}); err != nil {
			s.opts.Logger.Error("queueing notification failed", "err", err)
		}
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.retention_applied")
}

func (s *Server) adminAccountPurge(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	del := r.PostFormValue("delete_account") == "1"
	_, err := s.st.PurgeAccount(r.Context(), a.User.Actor(), id, r.PostFormValue("confirm"), del)
	switch {
	case errors.Is(err, store.ErrConfirm):
		s.renderAccount(w, r, http.StatusUnprocessableEntity, id, nil, func(_ *accountPageData, p *Page) { p.Error = "purge.mismatch" })
	case errors.Is(err, store.ErrBusy):
		redirect(w, r, "/admin/accounts/"+itoa(id)+"?err=flash.sync_running")
	case err != nil:
		s.notFoundOr(w, r, err)
	case del:
		redirect(w, r, "/admin/accounts?ok=flash.purged")
	default:
		redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.purged")
	}
}

func (s *Server) adminAccountAuth(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	mode, user, secret := r.PostFormValue("auth_mode"), strings.TrimSpace(r.PostFormValue("username")), r.PostFormValue("secret")
	if mode == "service_account" {
		secret = "" // the server's service account
	}
	key := ""
	switch {
	case mode != "app_password" && mode != "service_account":
		key = "accounts.bad_mode"
	case user == "" || len(user) > 254 || len(secret) > 4096:
		key = "accounts.bad_secret"
	case mode == "app_password" && secret == "":
		key = "accounts.bad_secret"
	}
	if key == "" {
		err := s.st.SetAccountAuth(r.Context(), a.User.Actor(), s.opts.Box, id, mode, user, secret)
		switch {
		case errors.Is(err, store.ErrInvalid):
			key = "acc.no_service"
		case err != nil:
			s.notFoundOr(w, r, err)
			return
		default:
			redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved")
			return
		}
	}
	s.renderAccount(w, r, http.StatusUnprocessableEntity, id, nil, func(_ *accountPageData, p *Page) { p.Error = key })
}

type adminAccountsData struct {
	Accounts []store.AccountView
	Retest   []importer.Result
	Retested bool
}

func (s *Server) adminAccountsRetest(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	accs, err := s.st.VisibleAccounts(ctx, adminView)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var ids []int64
	for _, acc := range accs {
		if acc.LastStatus == "failed" {
			ids = append(ids, acc.ID)
		}
	}
	res, err := s.retest(w, r, a, ids, r.PostFormValue("enable") == "1")
	if err != nil {
		return
	}
	if accs, err = s.st.VisibleAccounts(ctx, adminView); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_accounts", s.page(r, "nav.accounts", adminAccountsData{Accounts: accs, Retest: res, Retested: true}))
}

// retest runs importer.Retest with one bulk run at a time per process.
func (s *Server) retest(w http.ResponseWriter, r *http.Request, a *Auth, ids []int64, enable bool) ([]importer.Result, error) {
	select {
	case s.retestSem <- struct{}{}:
		defer func() { <-s.retestSem }()
	default:
		s.errorPageKey(w, r, http.StatusTooManyRequests, "error.429")
		return nil, errors.New("busy")
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	res, err := importer.Retest(r.Context(), s.st, s.opts.Syncer.Client, ids, enable, a.User.Actor(), 8)
	if err != nil {
		s.serverError(w, r, err)
	}
	return res, err
}

// importRetest re-tests the failed accounts of an import run and enables
// the ones that pass if the import had created them disabled.
func (s *Server) importRetest(w http.ResponseWriter, r *http.Request, a *Auth) {
	wz, _, ok := s.wizard(w, r, a)
	if !ok {
		return
	}
	var results []importer.Result
	_ = json.Unmarshal(wz.Results, &results)
	var ids []int64
	for _, res := range results {
		if res.Status == importer.StatusFailed && res.AccountID > 0 {
			ids = append(ids, res.AccountID)
		}
	}
	if len(ids) > 0 {
		fresh, err := s.retest(w, r, a, ids, true)
		if err != nil {
			return
		}
		byID := map[int64]importer.Result{}
		for _, x := range fresh {
			byID[x.AccountID] = x
		}
		for i, res := range results {
			if x, ok := byID[res.AccountID]; ok && res.AccountID > 0 {
				results[i] = x
			}
		}
		if err := s.st.SetWizardResults(r.Context(), a.Session.ID, wz.ID, results); err != nil {
			s.notFoundOr(w, r, err)
			return
		}
	}
	redirect(w, r, "/admin/import/"+itoa(wz.ID)+"/done?ok=flash.retested")
}

// --- audit log ---

const auditPageSize = 50

type auditData struct {
	Entries []store.AuditEntry
	Actions []string
	F       auditForm
	NextURL string
	CSVURL  string
	First   bool
}

type auditForm struct {
	Actor, Action, TargetType, TargetID, From, To, Q string
}

// auditFilter parses the filter query; dates are days in the UI timezone.
func (s *Server) auditFilter(q url.Values) (store.AuditFilter, auditForm, bool) {
	trim := func(k string, n int) string {
		v := strings.TrimSpace(q.Get(k))
		if len(v) > n {
			v = v[:n]
		}
		return v
	}
	f := auditForm{Actor: trim("actor", 100), Action: trim("action", 100), TargetType: trim("target_type", 50),
		TargetID: trim("target_id", 50), From: trim("from", 10), To: trim("to", 10), Q: trim("q", 200)}
	af := store.AuditFilter{Actor: f.Actor, Action: f.Action, TargetType: f.TargetType, TargetID: f.TargetID, Text: f.Q}
	af.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	for _, x := range []struct {
		v   string
		dst **time.Time
		add int
	}{{f.From, &af.From, 0}, {f.To, &af.To, 1}} {
		if x.v == "" {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02", x.v, s.opts.Location)
		if err != nil {
			return af, f, false
		}
		t = t.AddDate(0, 0, x.add)
		*x.dst = &t
	}
	return af, f, true
}

func (f auditForm) query() url.Values {
	v := url.Values{}
	for k, x := range map[string]string{"actor": f.Actor, "action": f.Action, "target_type": f.TargetType,
		"target_id": f.TargetID, "from": f.From, "to": f.To, "q": f.Q} {
		if x != "" {
			v.Set(k, x)
		}
	}
	return v
}

func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request, _ *Auth) {
	af, form, ok := s.auditFilter(r.URL.Query())
	d := auditData{F: form, First: af.Before == 0}
	acts, err := s.st.AuditActions(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Actions = acts
	if !ok {
		p := s.page(r, "audit.title", d)
		p.Error = "audit.bad_date"
		s.render(w, r, http.StatusUnprocessableEntity, "admin_audit", p)
		return
	}
	entries, more, err := s.st.AuditPage(r.Context(), af, auditPageSize)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Entries = entries
	q := form.query()
	d.CSVURL = "/admin/audit.csv?" + q.Encode()
	if more {
		q.Set("before", strconv.FormatInt(entries[len(entries)-1].ID, 10))
		d.NextURL = "/admin/audit?" + q.Encode()
	}
	s.render(w, r, http.StatusOK, "admin_audit", s.page(r, "audit.title", d))
}

// csvSafe neutralizes spreadsheet formulas: cells starting with = + - @
// (or tab / CR, which some programs strip first) get a leading apostrophe.
func csvSafe(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

func (s *Server) adminAuditCSV(w http.ResponseWriter, r *http.Request, a *Auth) {
	af, form, ok := s.auditFilter(r.URL.Query())
	if !ok {
		s.errorPage(w, r, http.StatusBadRequest)
		return
	}
	af.Before = 0
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition("audit-"+time.Now().In(s.opts.Location).Format("20060102-1504")+".csv"))
	w.Header().Set("Cache-Control", "no-store")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Minute))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"id", "time", "actor", "action", "target_type", "target_id", "details"})
	n := 0
	err := s.st.AuditEach(r.Context(), af, func(e store.AuditEntry) error {
		if err := cw.Write([]string{strconv.FormatInt(e.ID, 10), e.TS.UTC().Format(time.RFC3339), csvSafe(e.Actor), csvSafe(e.Action),
			csvSafe(e.TargetType), csvSafe(e.TargetID), csvSafe(string(e.Details))}); err != nil {
			return err
		}
		if n++; n%500 == 0 {
			cw.Flush()
		}
		return cw.Error()
	})
	cw.Flush()
	if err != nil {
		s.opts.Logger.Error("audit export failed", "request_id", RequestID(r.Context()), "err", err)
	}
	s.audit(r.Context(), a.User.Actor(), "audit.export", "", "", map[string]any{"filter": form.query().Encode(), "rows": n, "complete": err == nil})
}

// prettyJSON indents audit details for display (escaped by the template).
func prettyJSON(b []byte) string {
	var out bytes.Buffer
	if json.Indent(&out, b, "", "  ") != nil {
		return string(b)
	}
	return out.String()
}

// ActionLabel is the localized label of an audit action (raw if unknown).
func (p *Page) ActionLabel(action string) string {
	if k := "audit.action." + action; p.s.hasKey(k) {
		return p.T(k)
	}
	return action
}

// ActorLabel renders an audit/job actor key: username for "user:<id>:<name>",
// "CLI" for the command line, "System" for background actors.
func (p *Page) ActorLabel(actor string) string {
	if parts := strings.SplitN(actor, ":", 3); len(parts) == 3 && parts[0] == "user" {
		return parts[2]
	}
	if actor == "cli" {
		return p.T("actor.cli")
	}
	return p.T("actor.system")
}

// KindCounts renders per-kind counts like "3 events, 1 task" in a stable order.
func (p *Page) KindCounts(m map[string]int) string {
	var out []string
	for _, k := range []string{"event", "todo", "contact", "other"} {
		if n := m[k]; n > 0 {
			out = append(out, p.TN("kindn."+k, n))
		}
	}
	return strings.Join(out, ", ")
}

// DetailIP returns the "ip" field of audit details ("" if none).
func (p *Page) DetailIP(details []byte) string {
	var d struct {
		IP string `json:"ip"`
	}
	_ = json.Unmarshal(details, &d)
	return d.IP
}

// NextSync renders when an account syncs next ("—" if disabled).
func (p *Page) NextSync(a store.AccountView) template.HTML {
	if !a.Enabled {
		return p.Dash()
	}
	t := store.SchedState{ID: a.ID, Last: a.LastSyncAt, Interval: a.SyncInterval, Failures: a.Failures}.Due(p.s.opts.SyncInterval)
	if t.IsZero() || t.Before(time.Now()) {
		return template.HTML(template.HTMLEscapeString(p.T("sync.due_now"))) //nolint:gosec // escaped
	}
	return p.Time(t)
}

// --- dashboard health ---

type healthData struct {
	store.OpsCounts
	Failing   []store.AccountView
	Next      []nextSync
	Retention []store.AccountView
}

type nextSync struct {
	Account store.AccountView
	At      time.Time
}

func (s *Server) health(ctx context.Context, accs []store.AccountView) (*healthData, error) {
	ops, err := s.st.Ops(ctx)
	if err != nil {
		return nil, err
	}
	h := &healthData{OpsCounts: ops}
	for _, a := range accs {
		if a.Enabled && a.Failures > 0 {
			h.Failing = append(h.Failing, a)
		}
		if a.RetentionDays > 0 || a.RetentionCutoff != nil {
			h.Retention = append(h.Retention, a)
		}
		if a.Enabled {
			at := store.SchedState{ID: a.ID, Last: a.LastSyncAt, Interval: a.SyncInterval, Failures: a.Failures}.Due(s.opts.SyncInterval)
			h.Next = append(h.Next, nextSync{a, at})
		}
	}
	slices.SortFunc(h.Next, func(x, y nextSync) int { return x.At.Compare(y.At) })
	if len(h.Next) > 5 {
		h.Next = h.Next[:5]
	}
	return h, nil
}

// Err localizes a stored sync error text (guard messages, error category).
func (p *Page) Err(text string) string { return syncer.Localize(text, p.T) }
