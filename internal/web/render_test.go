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
	acc2 := acc
	acc2.ID, acc2.Enabled, acc2.LastStatus, acc2.LastSyncAt = 2, false, "", nil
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
	scope := scopeData{Accounts: []store.AccountView{acc, acc2}, Groups: groupCollections(cols), Account: 1, Collection: 2, ForExport: true}
	return map[string]any{
		"login":            loginData{Next: "/x", Username: "admin"},
		"totp":             loginData{Next: "/"},
		"enroll":           enrollData{QR: qr, Secret: "ABCD EFGH", Forced: true},
		"recovery_codes":   []string{"aaaa-bbbb-cccc-dddd"},
		"password":         passwordData{Forced: true},
		"error":            map[string]string{"Key": "error.404"},
		"landing":          nil,
		"dashboard":        dashboardData{Accounts: []store.AccountView{acc, acc2}, Runs: runs, Scheduler: &sched},
		"archive_accounts": []store.AccountView{acc},
		"archive_account":  archiveAccountData{Account: acc, Collections: cols},
		"archive_collection": archiveCollectionData{Collection: cols[1], Items: items, Kind: "event", Deleted: true, Title: "x",
			Total: 2, Page: 2, Pages: 3, PrevURL: "/p1", NextURL: "/p3"},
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
			Removed: []removedRow{{store.ServerAccount{ID: 1, Email: "gone@x", Enabled: true}, "missing"}, {store.ServerAccount{ID: 2, Email: "off@x"}, "inactive"}}},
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
		"admin_accounts":    []store.AccountView{acc, acc2},
		"admin_account_new": accountNewData{Form: accountForm{AuthMode: "service_account"}, Servers: []store.Server{{ID: 1, Name: "mail"}}},
		"admin_account": accountPageData{Account: acc, Form: accountForm{Email: acc.Email, AuthMode: "app_password"}, Status: st,
			Users: users, Assigned: []int64{2}, Runs: runs, Tested: true,
			Test: []dav.Collection{{Kind: "calendar", Href: "/c/", DisplayName: "Cal"}}},
		"admin_account#empty": accountPageData{Account: acc2, Status: syncStatus{AccountID: 2, Active: true}},
		"admin_users":         users,
		"admin_user_new":      userFormData{User: store.User{Role: "user"}},
		"admin_user":          userFormData{User: users[1], Accounts: []store.AccountView{acc}, Assigned: []int64{1}},
		"admin_settings":      settingsData{Require2FA: true, SyncInterval: time.Hour, Instance: "x", IdleTimeout: 2 * time.Hour, MaxAge: 24 * time.Hour},
		"profile": profileData{Sessions: []store.Session{{ID: []byte("12345678901234567890123456789012"), CreatedAt: now, LastSeenAt: now},
			{ID: make([]byte, 32), CreatedAt: now}}, CurrentID: make([]byte, 32), CodesLeft: 9},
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
	renderAll(t, s, &store.User{ID: 2, Username: "bob", Role: "user"})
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
	for name, body := range pages {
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
		"/\\evil": "/", "/a?b=c": "/a?b=c"} {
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
