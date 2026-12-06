// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// samplePages returns data for every page template, exercising most branches.
func samplePages(t *testing.T) map[string]any {
	t.Helper()
	now := time.Date(2026, 12, 4, 10, 30, 0, 0, time.UTC)
	acc := store.AccountView{ID: 1, ServerID: 1, ServerName: "mail", Email: "alice@example.com", DisplayName: "Alice",
		AuthMode: "app_password", Username: "alice@example.com", SyncInterval: 30 * time.Minute, Enabled: true,
		LastSyncAt: &now, LastStatus: "partial", LastError: "collection x: 500", Collections: 2, Items: 10, Versions: 12, Deleted: 1}
	acc.Failures, acc.RetentionDays, acc.RetentionCutoff, acc.Guards = 3, 30, &now, 2
	acc2 := acc
	acc2.ID, acc2.Enabled, acc2.LastStatus, acc2.LastSyncAt, acc2.Failures, acc2.RetentionDays, acc2.RetentionCutoff, acc2.Guards = 2, false, "", nil, 0, 0, nil, 0
	acc3 := acc2
	acc3.ID, acc3.Enabled, acc3.LastSyncAt, acc3.ServerCred = 3, true, &now, true
	guards := []guardRow{{Guard: store.Guard{CollectionID: 1, AccountID: 1, AccountEmail: "alice@example.com", CollectionName: "Work <b>",
		Scope: "items", Reason: "safety guard: 40 of 50 items would be deleted (more than 50% and more than 10); deletions not applied", Withheld: 40, Active: 50, DetectedAt: now, UpdatedAt: now},
		Items: []store.GuardItem{{ID: 1, Href: "/c/1.ics", Kind: "event", Title: "Meeting <b>"}, {ID: 2, Href: "/c/2.vcf", Kind: "contact"}}},
		{Guard: store.Guard{CollectionID: 2, AccountID: 1, AccountEmail: "a@x", CollectionHref: "/card/", Scope: "collection", Reason: "all vanished",
			DetectedAt: now, UpdatedAt: now, Override: "apply"}}}
	chans := []store.Channel{{ID: 1, Name: "Gotify LAN", Kind: "gotify", Enabled: true, MinSeverity: "warning", Events: store.EventKinds,
		LastStatus: "sent", LastAt: &now}, {ID: 2, Name: "Mail", Kind: "smtp", MinSeverity: "info", LastStatus: "failed", LastAt: &now,
		LastError: "smtp mail.example:587 auth: 535", Pending: 3}, {ID: 3, Name: "hook", Kind: "webhook", MinSeverity: "error"}}
	dlog := []store.Delivery{{ID: 1, Status: "sent", Attempts: 1, EventTS: now, FinishedAt: &now, Kind: "sync_failed", Severity: "error"},
		{ID: 2, Status: "pending", Attempts: 2, EventTS: now, Kind: "test", Severity: "info", LastError: "POST gotify.lan: unexpected status 401"},
		{ID: 3, Status: "failed", Attempts: 5, EventTS: now, Kind: "guard_triggered", Severity: "warning", LastError: "queue full"}}
	chanData := func(c store.Channel, cfg store.ChannelConfig) channelFormData {
		c.Config = cfg
		d := channelFormData{Channel: c, HasSecrets: true, Kinds: channelKinds, EventKinds: store.EventKinds, Severities: store.Severities,
			To: "a@x\nb@x", Tags: "warning, cal", Log: dlog}
		return d
	}
	audit := []store.AuditEntry{{ID: 9, TS: now, Actor: "user:1:admin", Action: "account.purge", TargetType: "account", TargetID: "3",
		Details: []byte(`{"items": 4, "note": "<script>x</script>"}`)}, {ID: 8, TS: now, Actor: "anonymous", Action: "made.up", Details: []byte(`{}`)},
		{ID: 7, TS: now, Actor: "user:1:admin", Action: "login.success", TargetType: "user", TargetID: "1", Details: []byte(`{"ip": "10.0.0.1"}`)}}
	health := &healthData{OpsCounts: store.OpsCounts{Guards: 2, PendingDeliveries: 1, FailedChannels: 1}, Failing: []store.AccountView{acc},
		Next: []nextSync{{acc, now}, {acc3, now}}, Retention: []store.AccountView{acc}}
	runs := []store.RunView{{Run: store.Run{ID: 1, AccountID: 1, StartedAt: now, FinishedAt: &now, Status: "success",
		Counts: store.RunCounts{New: 3, Changed: 1}}, AccountEmail: "alice@example.com"},
		{Run: store.Run{ID: 2, AccountID: 1, StartedAt: now, Status: "failed", Error: "boom"}, AccountEmail: "alice@example.com"}}
	cols := []store.CollectionView{{ID: 1, AccountID: 1, AccountEmail: "alice@example.com", Kind: "calendar", Href: "/dav/cal/",
		DisplayName: "Work", Items: 5, LastSeenAt: now}, {ID: 2, Kind: "addressbook", Href: "/dav/card/", DeletedAt: &now}}
	items := []store.ItemRow{{ID: 1, Kind: "event", Title: "Meeting", Start: &now, Versions: 2, UpdatedAt: &now},
		{ID: 2, Kind: "contact", Versions: 1, DeletedAt: &now}}
	v1 := store.Version{ID: 1, ItemID: 1, ItemKind: "event", No: 1, SHA256: make([]byte, 32), FetchedAt: now, Summary: "Meeting", Raw: "BEGIN:VCALENDAR\r\nSUMMARY:Meeting\r\nEND:VCALENDAR\r\n"}
	v2 := v1
	v2.ID, v2.No, v2.Summary, v2.Location, v2.Start, v2.End = 2, 2, "Meeting <b>", "Room", &now, &now
	v2.Attendees, v2.Emails, v2.Phones, v2.Categories = []string{"a@x"}, []string{"e@x"}, []string{"+1"}, []string{"c"}
	v2.Raw = "BEGIN:VCALENDAR\r\nSUMMARY:Meeting <b>\r\nEND:VCALENDAR\r\n"
	users := []store.User{{ID: 1, Username: "admin", Role: "admin", TOTPEnabled: true, LastLoginAt: &now},
		{ID: 2, Username: "bob", DisplayName: "Bob", Role: "user", Disabled: true, Language: "de", MustChangePassword: true}}
	sched := scheduler.Status{Started: now, Interval: time.Hour, Concurrency: 4, Active: []int64{1}}
	st := syncStatus{AccountID: 1, Enabled: true, Available: true, LastSyncAt: &now, LastStatus: "failed", LastError: "401"}
	qr, err := qrSVG("otpauth://totp/x:y?secret=ABC")
	if err != nil {
		t.Fatal(err)
	}
	mcSrv := store.Server{ID: 2, Kind: "mailcow", Name: "mc", BaseURL: "https://mc.example", LastAPIError: "x"}
	cols[0].RestoredBy = 3
	accR := acc
	accR.RestoreMode, accR.RestoreUsername, accR.RestoreTestedAt, accR.RestoreTestError = "app_password", "alice-write", &now, "PROPFIND /dav/: 401"
	accS := acc3
	accS.RestoreMode, accS.RestoreUsername, accS.RestoreTestedAt = "service_account", "c@x", &now
	src := &restore.Source{Kind: "collection", AccountID: 1, AccountEmail: "alice@example.com", CollectionID: 1, CollectionKind: "calendar",
		Label: "alice@example.com/Work <b>", OrigName: "Work", Cutoff: &now}
	rin := restoreInput{CollectionID: 1, At: "2026-12-01T10:00", IncludeDeleted: true, Target: 1, Name: "Restored-2026-12-04 1130 Work", Strip: true}
	plan := &restore.Plan{Job: store.RestoreJob{SourceKind: "collection", SourceLabel: "alice@example.com/Work", PointInTime: &now,
		CollectionKind: "calendar", CollectionName: "Restored-2026-12-04 1130 Work <b>", StripScheduling: true, TargetEmail: "alice@example.com"},
		Items: []restore.PlanItem{{RestoreJobItem: store.RestoreJobItem{ItemID: 1, Kind: "event", Title: "Meeting <b>", Name: "uid-1.ics", Deleted: true}, Size: 120, Scheduling: true, DupUID: true},
			{RestoreJobItem: store.RestoreJobItem{ItemID: 2, Kind: "todo", Name: "uid-2.ics"}, Size: 80}},
		Kinds: map[string]int{"event": 1, "todo": 1}, Deleted: 1, Bytes: 200, DupUIDs: 1, Scheduling: 1, Target: store.Account{ID: 1, Email: "alice@example.com"},
		TargetServer: "mail", SourceCutoff: &now, At: now}
	plan2 := *plan
	plan2.Job.StripScheduling, plan2.Job.NewUIDs, plan2.Job.PointInTime = false, true, nil
	job := store.RestoreJob{ID: 7, CreatedBy: "user:1:admin", CreatedAt: now, SourceKind: "items", SourceLabel: "alice@example.com/2 selected items",
		PointInTime: &now, IncludeDeleted: true, TargetAccountID: 3, TargetEmail: "c@x", CollectionKind: "calendar", CollectionName: "Restored <b>",
		CollectionHref: "/dav/cal/c%40x/restored-ab12/", Status: "running", Total: 10, Written: 4, Failed: 1, CancelRequested: true, StartedAt: &now,
		Splits: []store.RestoreSplit{{Component: "VTODO", Name: "Restored <b> (Tasks)", Segment: "restored-ab12-todo", Href: "/dav/cal/c%40x/restored-ab12-todo/"}}}
	jobDone := job
	jobDone.Status, jobDone.CancelRequested, jobDone.FinishedAt, jobDone.ArchivedID, jobDone.Error, jobDone.SourceKind, jobDone.PointInTime =
		"partial", false, &now, 5, "some items failed", "version", nil
	jitems := []store.RestoreJobItem{{ItemID: 1, Title: "Meeting <b>", Name: "a.ics", Status: "written", NewUID: "8c1d…"},
		{ItemID: 2, Name: "b.ics", Status: "failed", HTTPStatus: 403, Error: "PUT /dav/cal/x/b.ics: status 403 (valid-calendar-data)"},
		{Name: "c.ics", Status: "pending"}, {ItemID: 4, Name: "d.ics", Status: "skipped"}, {ItemID: 5, Name: "e.ics", Status: "attempted"}}
	scope := scopeData{Accounts: []store.AccountView{acc, acc2}, Groups: groupCollections(cols), Account: 1, Collection: 2, ForExport: true}
	return map[string]any{
		"login":                    loginData{Next: "/x", Username: "admin"},
		"totp":                     loginData{Next: "/"},
		"enroll":                   enrollData{QR: qr, Secret: "ABCD EFGH", Forced: true},
		"recovery_codes":           []string{"aaaa-bbbb-cccc-dddd"},
		"password":                 passwordData{Forced: true},
		"error":                    map[string]string{"Key": "error.404"},
		"landing":                  nil,
		"dashboard":                dashboardData{Accounts: []store.AccountView{acc, acc2}, Runs: runs, Scheduler: &sched, Health: health},
		"dashboard#healthy":        dashboardData{Health: &healthData{}},
		"admin_guards":             guards,
		"admin_guards#none":        []guardRow{},
		"admin_notifications":      notifyListData{Channels: chans, Language: "de", Threshold: 2},
		"admin_notifications#none": notifyListData{Language: "en", Threshold: 1},
		"admin_channel":            chanData(chans[0], store.ChannelConfig{URL: "https://gotify.lan", Priority: 5}),
		"admin_channel#smtp": chanData(chans[1], store.ChannelConfig{Host: "mail.example", Port: 587, TLS: "none", Username: "u",
			From: "a@x", To: []string{"a@x"}}),
		"admin_channel#webhook": chanData(chans[2], store.ChannelConfig{URL: "https://hook", Auth: "header", HeaderName: "X-Key", Sign: true}),
		"admin_channel#new": channelFormData{Channel: store.Channel{Kind: "ntfy", Enabled: true, MinSeverity: "warning",
			Config: store.ChannelConfig{Auth: "basic", Tags: []string{"x"}}}, Kinds: channelKinds, EventKinds: store.EventKinds, Severities: store.Severities},
		"admin_audit": auditData{Entries: audit, Actions: []string{"account.purge", "login.success", "made.up"},
			F: auditForm{Actor: "admin", Action: "login.success", From: "2026-12-01"}, NextURL: "/admin/audit?before=7", CSVURL: "/admin/audit.csv?"},
		"admin_audit#first": auditData{First: true},
		"archive_accounts":  []store.AccountView{acc},
		"archive_account":   archiveAccountData{Account: acc, Collections: cols},
		"archive_collection": archiveCollectionData{Collection: cols[1], Items: items, Kind: "event", Deleted: true, Title: "x",
			Total: 2, Page: 2, Pages: 3, PrevURL: "/p1", NextURL: "/p3",
			Deletions: []store.CollectionDeletion{{DeletedAt: now, RestoredAt: &now}, {DeletedAt: now}}},
		"archive_item": archiveItemData{Item: store.ItemView{ItemRow: items[0], AccountID: 1, AccountEmail: "a", CollectionID: 1,
			CurrentVersionID: 2, FirstSeenAt: now, LastSeenAt: now}, Versions: []store.Version{v2, v1}, Shown: v2,
			DiffA: &v1, DiffB: &v2, Diff: lineDiff(v1.Raw, v2.Raw)},
		"search": &searchData{scopeData: scope, Q: "Renée", Kind: "event", From: "2026-12-01", To: "2026-12-31", Deleted: true,
			AllVersions: true, Searched: true, Page: 2, Pages: 3, PrevURL: "/p1", NextURL: "/p3",
			Res: store.SearchResult{Total: 1000, Capped: true, Mode: "trgm", Hits: []store.SearchHit{
				{ItemID: 1, VersionID: 3, VersionNo: 1, Versions: 2, Kind: "event", Title: "Team <b>", TitleHL: store.HLStart + "Team" + store.HLStop + " <b>", Start: &now, DeletedAt: &now,
					AccountEmail: "a@x", CollectionName: "Work", Snippet: "Meet " + store.HLStart + "Renée" + store.HLStop + " <script>"},
				{ItemID: 2, VersionID: 4, VersionNo: 1, Versions: 1, Current: true, Kind: "contact", Email: "r@x", Org: "ACME"},
				{ItemID: 3, VersionID: 5, Current: true, Kind: "todo", Due: &now}}}},
		"search#empty": &searchData{scopeData: scope, Searched: true},
		"search#start": &searchData{},
		"export":       exportData{scopeData: scope, At: "2026-12-01T10:00", IncludeDeleted: true, Zone: "Europe/Berlin"},
		"export#none":  exportData{scopeData: scopeData{ForExport: true}},
		"admin_servers": serversData{Servers: []store.Server{{ID: 1, Kind: "stalwart", Name: "mail", BaseURL: "https://m"},
			{ID: 2, Kind: "generic", Name: "x", TLSSkipVerify: true}, {ID: 3, Kind: "mailcow", Name: "y", CAPEM: "pem"}}, Counts: map[int64]int{1: 2}},
		"admin_server": serverFormData{Server: store.Server{ID: 1, Kind: "stalwart", Name: "mail", LastAPICheckAt: &now}, Accounts: 1,
			Caps: provider.Caps("stalwart"), APITest: &apiResult{OK: true, Count: 3}},
		"admin_server#mailcow": serverFormData{Server: mcSrv, Caps: provider.Caps("mailcow"),
			APITest: &apiResult{ErrKind: "forbidden", Msg: "Mailcow API: api access denied for ip 10.0.0.1"}, RemovedChecked: true,
			Removed: []removedRow{{ServerAccount: store.ServerAccount{ID: 1, Email: "gone@x", Enabled: true}, Reason: "missing"}, {ServerAccount: store.ServerAccount{ID: 2, Email: "off@x"}, Reason: "inactive"}}},
		"admin_server#generic":      serverFormData{Server: store.Server{ID: 3, Kind: "generic", Name: "g"}, Caps: provider.Caps("generic")},
		"admin_server#removed_none": serverFormData{Server: mcSrv, Caps: provider.Caps("mailcow"), APITest: &apiResult{OK: true}, RemovedChecked: true},
		"import_start": importStartData{ServerID: 1, Result: &apiResult{ErrKind: "unauthorized", Msg: "Mailcow API: authentication failed"},
			Servers: []importServer{{store.Server{ID: 1, Kind: "stalwart", Name: "st", LastAPICheckAt: &now}, provider.Caps("stalwart")},
				{mcSrv, provider.Caps("mailcow")}, {store.Server{ID: 3, Kind: "generic", Name: "g"}, provider.Caps("generic")}}},
		"import_start#none": importStartData{},
		"import_accounts": importAccountsData{WizardID: 1, Server: mcSrv, Domains: []string{"a.example"}, Q: "x", Domain: "a.example",
			Show: "new", Page: 2, Pages: 3, Matching: 120, Selected: 2, Remote: 2000, Archived: 1, Max: 500,
			Rows: []wizardRow{{RemoteAccount: provider.RemoteAccount{Email: "a@a.example", Name: "A <b>", Domain: "a.example", Active: true, Kind: "user"}, Key: "a@a.example", Selected: true},
				{RemoteAccount: provider.RemoteAccount{Email: "b@a.example", Domain: "a.example", Kind: "shared"}, Key: "b@a.example", AccountID: 4},
				{RemoteAccount: provider.RemoteAccount{Email: "g@a.example", Domain: "a.example", Active: true, Kind: "group"}, Key: "g@a.example"}}},
		"import_accounts#empty": importAccountsData{WizardID: 1, Server: mcSrv, Page: 1, Pages: 1},
		"import_auth": importAuthData{WizardID: 1, Server: mcSrv, Mode: "app_password", Users: users, UserIDs: []int64{2}, DisableFailed: true,
			Accounts: []provider.RemoteAccount{{Email: "A@x.example", Name: "A"}, {Email: "b@x.example"}}},
		"import_auth#service": importAuthData{WizardID: 1, Server: store.Server{ID: 1, Kind: "stalwart", ServiceUsername: "svc@x"}, CanService: true,
			Mode: "service_account", Accounts: []provider.RemoteAccount{{Email: "a@x"}}},
		"import_auth#stalwart_nosvc": importAuthData{WizardID: 1, Server: store.Server{ID: 1, Kind: "stalwart"}, Mode: "app_password",
			Accounts: []provider.RemoteAccount{{Email: "a@x"}}},
		"import_done": importDoneData{WizardID: 1, Server: mcSrv, CanSync: true,
			Counts: map[string]int{"ok": 1, "failed": 1, "exists": 1, "skipped": 1, "error": 1},
			Results: []importer.Result{{Email: "a@x", AccountID: 1, Status: "ok", Enabled: true, Calendars: 2, AddressBooks: 1},
				{Email: "b@x", AccountID: 2, Status: "failed", ErrKind: "auth", Error: "PROPFIND /: unexpected status 401"},
				{Email: "c@x", Status: "exists"}, {Email: "d@x", Status: "skipped"}, {Email: "e@x", Status: "error", ErrKind: "other"}}},
		"admin_accounts": adminAccountsData{Accounts: []store.AccountView{acc, acc2, acc3}, Retested: true,
			Retest: []importer.Result{{Email: "a@x", AccountID: 1, Status: "ok", Enabled: true}, {Email: "b@x", AccountID: 2, Status: "failed", ErrKind: "auth", Error: "401"}}},
		"admin_accounts#none":  adminAccountsData{Accounts: []store.AccountView{acc}, Retested: true},
		"admin_accounts#empty": adminAccountsData{},
		"admin_account_new":    accountNewData{Form: accountForm{AuthMode: "service_account"}, Servers: []store.Server{{ID: 1, Name: "mail"}}},
		"admin_account": accountPageData{Account: acc, Form: accountForm{Email: acc.Email, AuthMode: "app_password"}, Status: st,
			Users: users, Assigned: []int64{2}, Runs: runs, Tested: true,
			Test: []dav.Collection{{Kind: "calendar", Href: "/c/", DisplayName: "Cal"}}, CanService: true,
			Preview: &store.RetentionCounts{Versions: 12, Items: 1, ItemVers: 3}, PreviewDays: 30, PreviewInput: 30, DefaultRetention: 365},
		"admin_account#restore": accountPageData{Account: accR, Status: st, CanService: true, RestoreTested: true, RestoreErr: "PROPFIND /dav/: 401"},
		"admin_account#restore_ok": accountPageData{Account: accS, Status: st, RestoreTested: true, RestoreHomes: []restore.HomeCheck{
			{Kind: "calendar", Href: "/dav/cal/c/", Privileges: []string{"all", "read"}, CanCreate: true}, {Kind: "addressbook", Href: "/dav/card/c/", Privileges: []string{"read"}}}},
		"restore_form": restoreFormData{In: rin, Source: src, Targets: []store.AccountView{acc, accR, accS}, Now: "2026-12-04T11:30", Zone: "Europe/Berlin"},
		"restore_form#items": restoreFormData{In: restoreInput{ItemIDs: []int64{1, 2}, Target: 3, Name: "x"}, Targets: []store.AccountView{accS},
			Source: &restore.Source{Kind: "items", ItemIDs: []int64{1, 2}, CollectionKind: "addressbook", Label: "a@x/2 selected items"}},
		"restore_form#version": restoreFormData{In: restoreInput{VersionID: 2, Name: "x", NewUIDs: true}, Targets: []store.AccountView{acc},
			Source: &restore.Source{Kind: "version", CollectionKind: "calendar", Label: "a@x/Work v2", Version: &v2}},
		"restore_preview": restoreFormData{In: rin, Plan: plan, Shown: plan.Items[:1], AtExact: "2026-12-04T10:30:00Z", BeforeCut: true,
			Targets: []store.AccountView{acc}, Target: &acc},
		"restore_preview#nocred": restoreFormData{In: restoreInput{ItemIDs: []int64{1}}, Plan: &plan2, Shown: plan2.Items, NoCred: true},
		"restore_job":            restoreJobData{Job: job, Items: jitems, Total: 5, Page: 1, Pages: 2, ServerURL: "https://mail.example/dav/cal/c%40x/restored-ab12/", Running: true},
		"restore_job#done":       restoreJobData{Job: jobDone, Items: jitems[1:2], Total: 1, Failed: true, Page: 2, Pages: 2},
		"restore_job#queued":     restoreJobData{Job: store.RestoreJob{ID: 8, Status: "queued", SourceKind: "collection", CollectionName: "x", CollectionKind: "addressbook", CreatedAt: now}, Page: 1, Pages: 1},
		"restore_jobs": restoreJobsData{Jobs: []store.RestoreJob{job, jobDone}, Accounts: []store.AccountView{acc}, Statuses: store.JobStatuses,
			Status: "partial", Account: 1, Page: 2, Pages: 3, PrevURL: "/p1", NextURL: "/p3"},
		"restore_jobs#none": restoreJobsData{Statuses: store.JobStatuses, Page: 1, Pages: 1},
		"admin_account#svc": accountPageData{Account: acc3, Status: syncStatus{AccountID: 3, Enabled: true, Available: true, Account: acc3},
			DefaultRetention: 90},
		"admin_account#empty": accountPageData{Account: acc2, Status: syncStatus{AccountID: 2, Active: true}},
		"admin_users":         users,
		"admin_user_new":      userFormData{User: store.User{Role: "user"}},
		"admin_user":          userFormData{User: users[1], Accounts: []store.AccountView{acc}, Assigned: []int64{1}},
		"admin_settings":      settingsData{RetentionDays: 365, AuditRetention: 730, Require2FA: true, SyncInterval: time.Hour, Instance: "x", IdleTimeout: 2 * time.Hour, MaxAge: 24 * time.Hour},
		"profile": profileData{Sessions: []store.Session{{ID: []byte("12345678901234567890123456789012"), CreatedAt: now, LastSeenAt: now},
			{ID: make([]byte, 32), CreatedAt: now}}, CurrentID: make([]byte, 32), CodesLeft: 9, Security: audit},
	}
}

func renderAll(t *testing.T, s *Server, user *store.User) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, data := range samplePages(t) {
		if user == nil && name == "profile" {
			continue // only reachable when logged in
		}
		for _, lang := range []string{"en", "de"} {
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x?ok=flash.saved&err=flash.sync_running", nil)
			req.Header.Set("Accept-Language", lang)
			if user != nil {
				u := *user
				u.Language = lang
				req = req.WithContext(context.WithValue(req.Context(), authKey, &Auth{User: u, Session: store.Session{CSRF: "tok", State: store.SessionActive}}))
			}
			rec := httptest.NewRecorder()
			p := s.page(req, "nav.dashboard", data)
			p.Error = "form.conflict"
			tmpl, _, _ := strings.Cut(name, "#") // "page#variant" renders page with other data
			s.render(rec, req, 200, tmpl, p)
			if rec.Code != 200 {
				t.Errorf("%s/%s: status %d", name, lang, rec.Code)
			}
			out[name+"/"+lang] = rec.Body.String()
		}
	}
	return out
}

func TestRenderAllPagesBothLanguages(t *testing.T) {
	s := newTestServer(t, Options{})
	var mu sync.Mutex
	missing := map[string]bool{}
	s.onMissing = func(lang, key string) { mu.Lock(); missing[lang+":"+key] = true; mu.Unlock() }
	admin := &store.User{ID: 1, Username: "admin", Role: "admin", TOTPEnabled: true}

	covered := map[string]bool{}
	for name := range samplePages(t) {
		tmpl, _, _ := strings.Cut(name, "#")
		covered[tmpl] = true
	}
	for n := range s.pages {
		if !covered[n] {
			t.Errorf("template %s has no sample data", n)
		}
	}
	pages := renderAll(t, s, admin)
	userPages := renderAll(t, s, &store.User{ID: 2, Username: "bob", Role: "user"})
	// Restore entry points (links, checkboxes) exist for admins only.
	for _, p := range []string{"archive_collection/en", "archive_item/de", "search/en"} {
		if !strings.Contains(pages[p], "/admin/restore/new") || strings.Contains(userPages[p], "/admin/restore") || strings.Contains(userPages[p], `name="item"`) {
			t.Errorf("%s: restore controls wrong for role", p)
		}
	}
	if !strings.Contains(pages["archive_collection/en"], `form="restore-sel" name="item" type="checkbox" value="1"`) {
		t.Error("restore checkboxes missing")
	}
	if a := pages["admin_account#restore/en"]; !strings.Contains(a, `name="restore_secret" type="password"`) || strings.Contains(a, `name="restore_secret" type="password" autocomplete="new-password" maxlength="4096" value`) {
		t.Error("restore secret field not write-only")
	}
	renderAll(t, s, nil)
	if len(missing) > 0 {
		var keys []string
		for k := range missing {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("missing translation keys:\n%s", strings.Join(keys, "\n"))
	}
	// Search snippets: escaped first, only the sentinels become <mark>.
	sr := pages["search/de"]
	if !strings.Contains(sr, "Meet <mark>Renée</mark> &lt;script&gt;") || strings.Contains(sr, "Team <b>") ||
		!strings.Contains(sr, "Treffer in Version 1 von 2") || !strings.Contains(sr, `<optgroup label="alice@example.com">`) {
		t.Fatal("search results not rendered safely")
	}
	// Autoescaping: raw iCal content and field values never become markup.
	item := pages["archive_item/en"]
	if strings.Contains(item, "Meeting <b>") || !strings.Contains(item, "Meeting &lt;b&gt;") {
		t.Fatal("item content not escaped")
	}
	if !strings.Contains(pages["dashboard/de"], `lang="de"`) || !strings.Contains(pages["dashboard/en"], `hx-headers='{"X-CSRF-Token":"tok"}'`) {
		t.Fatal("lang or CSRF header missing")
	}
	// Guard reasons are stored in English and rendered localized from their numbers.
	if g := pages["admin_guards/de"]; !strings.Contains(g, "Sicherheitsstopp: 40 von 50 Einträgen") || strings.Contains(g, "safety guard") {
		t.Fatal("guard reason not localized (de)")
	}
	if !strings.Contains(pages["admin_guards/en"], "Safety guard: 40 of 50 items") {
		t.Fatal("guard reason not localized (en)")
	}
	for name, body := range pages {
		if plain := strings.ReplaceAll(body, "sysAccount", ""); strings.HasSuffix(name, "/de") && (strings.Contains(plain, "Collection") || strings.Contains(plain, "Account")) {
			t.Errorf("%s: English terminology in German UI", name)
		}
		if strings.Contains(body, "style=") || strings.Contains(body, "<script>") || strings.Contains(body, "hx-on") {
			t.Errorf("%s: inline style/script found", name)
		}
	}
}

func TestLineDiff(t *testing.T) {
	ops := func(d []DiffLine) string {
		var b strings.Builder
		for _, l := range d {
			b.WriteString(l.Op + l.Text + "|")
		}
		return b.String()
	}
	for _, tc := range []struct{ a, b, want string }{
		{"a\nb\nc\n", "a\nb\nc\n", " a| b| c|"},
		{"a\nb\nc", "a\nx\nc", " a|-b|+x| c|"},
		{"a\r\nb\r\n", "a\r\nb\r\nc\r\n", " a| b|+c|"},
		{"", "x", "+x|"},
		{"x\ny", "", "-x|-y|"},
		{"a\nb\nc\nd", "b\nc\nd\ne", "-a| b| c| d|+e|"},
	} {
		if got := ops(lineDiff(tc.a, tc.b)); got != tc.want {
			t.Errorf("%q -> %q: got %s want %s", tc.a, tc.b, got, tc.want)
		}
	}
	// Large inputs fall back to remove+add without allocating a huge table.
	var a, b strings.Builder
	for i := range 3000 {
		a.WriteString("a" + itoa(int64(i)) + "\n")
		b.WriteString("b" + itoa(int64(i)) + "\n")
	}
	if d := lineDiff(a.String(), b.String()); len(d) != 6000 {
		t.Fatal(len(d))
	}
}

func TestFmtDur(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "", time.Hour: "1h", 30 * time.Minute: "30m", 90 * time.Minute: "1h30m", 10 * time.Second: "10s"} {
		if got := fmtDur(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{"/archive": "/archive", "": "/", "//evil.example": "/", "https://evil": "/",
		"/\\evil": "/", "/a?b=c": "/a?b=c", "/\t/evil.example": "/", "/\n/evil": "/", "/ /evil": "/", "/%09/evil": "/%09/evil",
		"/\x00x": "/", "/search?q=a%20b": "/search?q=a%20b"} {
		if got := safeNext(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestHighlight(t *testing.T) {
	for in, want := range map[string]string{
		"a " + store.HLStart + "b" + store.HLStop + " c":   "a <mark>b</mark> c",
		"<i>" + store.HLStart + "x&y":                      "&lt;i&gt;<mark>x&amp;y</mark>",
		store.HLStop + "x" + store.HLStart + store.HLStart: "x<mark></mark>",
		"plain \"quoted\"":                                 "plain &#34;quoted&#34;",
	} {
		if got := string(highlight(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestContentDisposition(t *testing.T) {
	for in, want := range map[string]string{
		"cca-a@x.de-all-20261205-1030.zip": `attachment; filename="cca-a@x.de-all-20261205-1030.zip"; filename*=UTF-8''cca-a%40x.de-all-20261205-1030.zip`,
		"cca-ä-Geburtstage_Ärzte.zip":      `attachment; filename="cca-_-Geburtstage__rzte.zip"; filename*=UTF-8''cca-%C3%A4-Geburtstage_%C3%84rzte.zip`,
	} {
		if got := contentDisposition(in); got != want {
			t.Errorf("%q:\n got %s\nwant %s", in, got, want)
		}
	}
}
