// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// restoreInput is the restore form, shared by the form, preview and start
// steps (the preview carries it in hidden fields).
type restoreInput struct {
	CollectionID   int64
	ItemIDs        []int64
	VersionID      int64
	At             string // datetime-local in ARCHIVER_TIMEZONE ("" = now)
	AtExact        string // RFC 3339 instant resolved by the preview
	IncludeDeleted bool
	Target         int64
	Name           string
	NewUIDs        bool
	Strip          bool
}

const datetimeLocal = "2006-01-02T15:04"

func ids(vals []string) []int64 {
	var out []int64
	for _, v := range vals {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func parseRestoreInput(v url.Values, defaults bool) restoreInput {
	in := restoreInput{ItemIDs: ids(v["item"]), At: strings.TrimSpace(v.Get("at")), AtExact: v.Get("at_exact"),
		IncludeDeleted: v.Get("include_deleted") == "1", Name: strings.TrimSpace(v.Get("name")), NewUIDs: v.Get("new_uids") == "1",
		Strip: v.Get("strip") == "1" || defaults}
	in.CollectionID, _ = strconv.ParseInt(v.Get("collection"), 10, 64)
	in.VersionID, _ = strconv.ParseInt(v.Get("version"), 10, 64)
	in.Target, _ = strconv.ParseInt(v.Get("target"), 10, 64)
	return in
}

// request converts the input; errKey is an i18n key for invalid values.
func (s *Server) request(in restoreInput) (restore.Request, string) {
	r := restore.Request{CollectionID: max(in.CollectionID, 0), ItemIDs: in.ItemIDs, VersionID: max(in.VersionID, 0),
		IncludeDeleted: in.IncludeDeleted, TargetAccountID: max(in.Target, 0), Name: in.Name, NewUIDs: in.NewUIDs, StripScheduling: in.Strip}
	switch {
	case in.AtExact != "":
		t, err := time.Parse(time.RFC3339Nano, in.AtExact)
		if err != nil {
			return r, "restore.err_at"
		}
		r.At = &t
	case in.At != "":
		t, err := time.ParseInLocation(datetimeLocal, in.At, s.opts.Location)
		if err != nil {
			return r, "restore.err_at"
		}
		r.At = &t
	}
	if r.At != nil && r.At.After(time.Now().Add(time.Minute)) {
		return r, "restore.err_at_future"
	}
	if len(r.Name) > 800 { // bytes; the rune limit is checked by the engine
		return r, "restore.err_name"
	}
	return r, ""
}

// restoreErrKey maps engine and store errors to i18n keys ("" = unexpected).
func restoreErrKey(err error) string {
	var re *restore.Error
	switch {
	case errors.As(err, &re):
		return re.Key
	case errors.Is(err, store.ErrNotFound):
		return "restore.err_source"
	}
	return ""
}

type restoreFormData struct {
	In        restoreInput
	Source    *restore.Source
	Targets   []store.AccountView
	Target    *store.AccountView // selected target (preview)
	Now       string             // datetime-local max
	Zone      string
	Plan      *restore.Plan
	Shown     []restore.PlanItem // preview list (capped)
	AtExact   string
	BeforeCut bool // point in time before the source's retention cutoff
	NoCred    bool // target has no restore credential: cannot start
}

const previewItems = 200

func (s *Server) restoreData(ctx context.Context, in restoreInput) (*restoreFormData, error) {
	d := &restoreFormData{In: in, Now: time.Now().In(s.opts.Location).Format(datetimeLocal), Zone: s.opts.Location.String()}
	var err error
	if d.Targets, err = s.st.VisibleAccounts(ctx, adminView); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Server) restoreUnavailable(w http.ResponseWriter, r *http.Request) bool {
	if s.opts.Restore == nil {
		s.errorPageKey(w, r, http.StatusServiceUnavailable, "error.restore_unavailable")
		return true
	}
	return false
}

// restoreForm shows the form for ?collection=ID, ?item=ID&item=ID or ?version=ID.
func (s *Server) restoreForm(w http.ResponseWriter, r *http.Request, _ *Auth) {
	if s.restoreUnavailable(w, r) {
		return
	}
	in := parseRestoreInput(r.URL.Query(), true)
	s.renderRestoreForm(w, r, http.StatusOK, in, "")
}

func (s *Server) renderRestoreForm(w http.ResponseWriter, r *http.Request, status int, in restoreInput, errKey string) {
	ctx := r.Context()
	req, _ := s.request(in)
	src, err := s.opts.Restore.Source(ctx, req)
	var re *restore.Error
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
		return
	case errors.As(err, &re): // no source, mixed kinds or too many items: error.restore_<x>
		s.errorPageKey(w, r, http.StatusUnprocessableEntity, "error.restore_"+strings.TrimPrefix(re.Key, "restore.err_"))
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	d, err := s.restoreData(ctx, in)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Source = src
	if d.In.Name == "" {
		d.In.Name = s.opts.Restore.DefaultName(src.OrigName, time.Now())
	}
	if d.In.Target == 0 {
		d.In.Target = src.AccountID
	}
	p := s.page(r, "restore.title", d)
	p.Error = errKey
	s.render(w, r, status, "restore_form", p)
}

func (s *Server) restorePreview(w http.ResponseWriter, r *http.Request, _ *Auth) {
	if s.restoreUnavailable(w, r) {
		return
	}
	in := parseRestoreInput(r.PostForm, false)
	in.AtExact = "" // the preview always resolves the form's own point in time
	req, key := s.request(in)
	if key != "" {
		s.renderRestoreForm(w, r, http.StatusUnprocessableEntity, in, key)
		return
	}
	plan, err := s.opts.Restore.Plan(r.Context(), req)
	if err != nil {
		if k := restoreErrKey(err); k != "" {
			s.renderRestoreForm(w, r, http.StatusUnprocessableEntity, in, k)
			return
		}
		s.serverError(w, r, err)
		return
	}
	d, err := s.restoreData(r.Context(), in)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Plan, d.In.Name = plan, plan.Job.CollectionName
	d.Shown = plan.Items[:min(len(plan.Items), previewItems)]
	d.AtExact = plan.At.UTC().Format(time.RFC3339Nano)
	d.BeforeCut = plan.SourceCutoff != nil && plan.Job.PointInTime != nil && plan.Job.PointInTime.Before(*plan.SourceCutoff)
	d.NoCred = plan.Target.RestoreMode == ""
	for i := range d.Targets {
		if d.Targets[i].ID == plan.Target.ID {
			d.Target = &d.Targets[i]
		}
	}
	s.render(w, r, http.StatusOK, "restore_preview", s.page(r, "restore.preview_title", d))
}

func (s *Server) restoreStart(w http.ResponseWriter, r *http.Request, a *Auth) {
	if s.restoreUnavailable(w, r) {
		return
	}
	in := parseRestoreInput(r.PostForm, false)
	req, key := s.request(in)
	if key != "" {
		s.renderRestoreForm(w, r, http.StatusUnprocessableEntity, in, key)
		return
	}
	id, _, err := s.opts.Restore.Create(r.Context(), a.User.Actor(), req)
	if err != nil {
		if k := restoreErrKey(err); k != "" {
			s.renderRestoreForm(w, r, http.StatusUnprocessableEntity, in, k)
			return
		}
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/restore/"+itoa(id)+"?ok=flash.restore_started")
}

type restoreJobData struct {
	Job       store.RestoreJob
	Items     []store.RestoreJobItem
	Total     int
	Failed    bool // filter: only failed items
	Page      int
	Pages     int
	ServerURL string // absolute URL of the new collection on the server
	Running   bool   // executed by this process right now
}

const jobItemsPerPage = 100

func (s *Server) loadRestoreJob(w http.ResponseWriter, r *http.Request) (*restoreJobData, bool) {
	ctx := r.Context()
	j, err := s.st.RestoreJob(ctx, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return nil, false
	}
	d := &restoreJobData{Job: j, Failed: r.URL.Query().Get("failed") == "1"}
	if s.opts.Restore != nil {
		d.Running = s.opts.Restore.Running(j.ID)
	}
	if j.CollectionHref != "" && j.TargetAccountID > 0 {
		if acc, err := s.st.GetAccount(ctx, j.TargetAccountID); err == nil {
			if srv, err := s.st.GetServer(ctx, acc.ServerID); err == nil {
				if u, err := url.Parse(srv.BaseURL); err == nil {
					d.ServerURL = (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: j.CollectionHref}).String()
				}
			}
		}
	}
	return d, true
}

func (s *Server) restoreJob(w http.ResponseWriter, r *http.Request, _ *Auth) {
	d, ok := s.loadRestoreJob(w, r)
	if !ok {
		return
	}
	d.Page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	d.Page = max(d.Page, 1)
	var err error
	d.Items, d.Total, err = s.st.RestoreJobItems(r.Context(), d.Job.ID, d.Failed, (d.Page-1)*jobItemsPerPage, jobItemsPerPage)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Pages = max(1, (d.Total+jobItemsPerPage-1)/jobItemsPerPage)
	s.render(w, r, http.StatusOK, "restore_job", s.page(r, "restore.job_title", d))
}

// restoreProgress is the htmx polling fragment of the job page.
func (s *Server) restoreProgress(w http.ResponseWriter, r *http.Request, _ *Auth) {
	d, ok := s.loadRestoreJob(w, r)
	if !ok {
		return
	}
	s.renderFragment(w, r, "restore_job", "restore_progress", s.page(r, "restore.job_title", d))
}

func (s *Server) restoreCancel(w http.ResponseWriter, r *http.Request, a *Auth) {
	if s.restoreUnavailable(w, r) {
		return
	}
	id := pathID(r)
	err := s.opts.Restore.Cancel(r.Context(), a.User.Actor(), id)
	switch {
	case errors.Is(err, store.ErrInvalid):
		redirect(w, r, "/admin/restore/"+itoa(id)+"?err=flash.restore_finished")
	case err != nil:
		s.notFoundOr(w, r, err)
	default:
		redirect(w, r, "/admin/restore/"+itoa(id)+"?ok=flash.restore_cancel")
	}
}

type restoreJobsData struct {
	Jobs     []store.RestoreJob
	Accounts []store.AccountView
	Statuses []string
	Status   string
	Account  int64
	Page     int
	Pages    int
	PrevURL  string
	NextURL  string
}

func (s *Server) restoreJobs(w http.ResponseWriter, r *http.Request, _ *Auth) {
	q := r.URL.Query()
	d := restoreJobsData{Statuses: store.JobStatuses}
	for _, st := range store.JobStatuses {
		if q.Get("status") == st {
			d.Status = st
		}
	}
	d.Account, _ = strconv.ParseInt(q.Get("account"), 10, 64)
	d.Page, _ = strconv.Atoi(q.Get("page"))
	d.Page = max(d.Page, 1)
	const per = 50
	jobs, total, err := s.st.RestoreJobs(r.Context(), store.JobFilter{Status: d.Status, AccountID: max(d.Account, 0), Offset: (d.Page - 1) * per, Limit: per})
	if err == nil {
		d.Accounts, err = s.st.VisibleAccounts(r.Context(), adminView)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Jobs, d.Pages = jobs, max(1, (total+per-1)/per)
	pageURL := func(n int) string {
		q.Set("page", strconv.Itoa(n))
		return "/admin/restore?" + q.Encode()
	}
	if d.Page > 1 {
		d.PrevURL = pageURL(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = pageURL(d.Page + 1)
	}
	s.render(w, r, http.StatusOK, "restore_jobs", s.page(r, "restore.jobs_title", d))
}

// adminRestoreCredential sets or removes an account's restore credential.
func (s *Server) adminRestoreCredential(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	mode := r.PostFormValue("restore_mode")
	username := strings.TrimSpace(r.PostFormValue("restore_username"))
	secret := r.PostFormValue("restore_secret")
	acc, err := s.st.GetAccount(r.Context(), id)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	if mode == "none" {
		mode = ""
	}
	if username == "" {
		username = acc.Email
	}
	// Keep the stored secret when only the username changes in app_password mode.
	if mode == "app_password" && secret == "" && acc.RestoreMode == "app_password" {
		if secret, err = acc.RestoreSecret(s.opts.Box); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	key := ""
	switch {
	case mode != "" && mode != "app_password" && mode != "service_account":
		key = "accounts.bad_mode"
	case len(username) > 254 || len(secret) > 4096:
		key = "form.too_long"
	case mode == "app_password" && secret == "":
		key = "accounts.bad_secret"
	}
	if key == "" {
		err = s.st.SetRestoreCredential(r.Context(), a.User.Actor(), s.opts.Box, id, mode, username, secret)
		if errors.Is(err, store.ErrInvalid) {
			key = "restore.cred_invalid"
		} else if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
	}
	if key != "" {
		s.renderAccount(w, r, http.StatusUnprocessableEntity, id, nil, func(_ *accountPageData, p *Page) { p.Error = key })
		return
	}
	redirect(w, r, "/admin/accounts/"+itoa(id)+"?ok=flash.saved#restore-h")
}

// adminRestoreTest checks write access with the restore credential (creates nothing).
func (s *Server) adminRestoreTest(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	if _, err := s.st.GetAccount(r.Context(), id); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	if s.restoreUnavailable(w, r) {
		return
	}
	tctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	homes, err := s.opts.Restore.TestWrite(tctx, id)
	cancel()
	msg := ""
	if err != nil {
		msg = err.Error() // DAV errors carry method, path and status only
		if errors.Is(err, restore.ErrNoCred) {
			msg = ""
		}
	}
	s.audit(r.Context(), a.User.Actor(), "account.restore_test", "account", itoa(id), map[string]any{"ok": err == nil, "homes": len(homes)})
	s.renderAccount(w, r, http.StatusOK, id, nil, func(d *accountPageData, p *Page) {
		d.RestoreTested, d.RestoreHomes, d.RestoreErr = true, homes, msg
		if errors.Is(err, restore.ErrNoCred) {
			d.RestoreErr = p.T("restore.err_no_credential")
		}
	})
}
