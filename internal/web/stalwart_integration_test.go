// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/stalwarttest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

// TestImportWizardStalwart runs the wizard against the real Stalwart test
// server: least-privilege API key for listing, a service account with only
// authenticate + impersonate for DAV, then a full sync of each user's data.
func TestImportWizardStalwart(t *testing.T) {
	sw := stalwarttest.New(t)
	d := sw.NewDomain()
	pw := map[string]string{}
	for _, n := range []string{"lister", "archiver", "alice", "bob"} {
		pw[n] = strings.ToUpper(n[:1]) + n[1:] + "-Pw-" + stalwarttest.Rand(8)
	}
	sw.CreateUsers(d,
		stalwarttest.User{Name: "lister", Password: pw["lister"], Permissions: stalwarttest.Replace("authenticate", "sysAccountGet", "sysAccountQuery", "sysApiKeyCreate")},
		stalwarttest.User{Name: "archiver", Password: pw["archiver"], Permissions: stalwarttest.Replace("authenticate", "impersonate")},
		stalwarttest.User{Name: "alice", Password: pw["alice"]},
		stalwarttest.User{Name: "bob", Password: pw["bob"]})
	key := sw.APIKey("lister@"+d.Name, pw["lister"], "authenticate", "sysAccountGet", "sysAccountQuery")
	for _, u := range []string{"alice", "bob"} {
		email := u + "@" + d.Name
		cal := "/dav/cal/" + url.PathEscape(email) + "/"
		sw.Do("PROPFIND", cal, email, pw[u], "", "") // first access creates the default calendar
		sw.Put(email, pw[u], cal+"default/e1.ics", "text/calendar", stalwarttest.Event(u+"-"+d.Name, "Meeting of "+u))
	}

	e := newEnv(t)
	e.srv.opts.Syncer = syncer.New(e.st, e.box, syncer.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	_, secret := e.createUser("root", store.RoleAdmin, true)
	c := e.client()
	c.loginTOTP("root", secret)

	r := c.post("/admin/servers/new", "/admin/servers/new", url.Values{"name": {"stalwart"}, "kind": {"stalwart"}, "base_url": {sw.URL}})
	srvPage := r.path
	c.post(srvPage, srvPage+"/api-key", url.Values{"api_key": {key}})
	if r := c.post(srvPage, srvPage+"/service-account", url.Values{"service_username": {"archiver@" + d.Name}, "service_secret": {pw["archiver"]}}); !strings.Contains(r.body, "archiver@"+d.Name) {
		t.Fatal("service account not stored")
	}
	r = c.post("/admin/import", "/admin/import", url.Values{"server_id": {strings.TrimPrefix(srvPage, "/admin/servers/")}})
	m := wizardRE.FindStringSubmatch(r.path + "/")
	if m == nil {
		t.Fatalf("wizard: %s %d %s", r.path, r.code, r.body)
	}
	wiz := "/admin/import/" + m[1]
	alice, bob := "alice@"+d.Name, "bob@"+d.Name
	r = c.post(wiz+"/accounts", wiz+"/accounts", url.Values{"q": {d.Name}, "shown": {alice, bob}, "sel": {alice, bob}, "action": {"continue"}})
	if r.path != wiz+"/auth" || !strings.Contains(r.body, `value="service_account" checked`) {
		t.Fatalf("step 3: %s", r.path)
	}
	// Passwords posted in service-account mode (hidden column) are ignored.
	r = c.post(wiz+"/auth", wiz+"/auth", url.Values{"auth_mode": {"service_account"}, "disable_failed": {"1"}, "pw:" + alice: {"ignored-bogus"}})
	if r.path != wiz+"/done" || strings.Count(r.body, `st-success">Created, connection OK`) != 2 {
		t.Fatalf("step 4: %s\n%s", r.path, r.body)
	}
	accs, _ := e.st.ListAccounts(context.Background())
	sy := syncer.New(e.st, e.box, syncer.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, a := range accs {
		if !a.UsesServerCredential() || !a.Enabled {
			t.Fatalf("%+v", a)
		}
		sum, err := sy.SyncAccount(context.Background(), a.ID, "test")
		if err != nil || sum.Status != "success" || sum.New != 1 {
			t.Fatalf("%s: %+v %v", a.Email, sum, err)
		}
		var title string
		_ = e.st.Pool.QueryRow(context.Background(), `SELECT v.summary FROM items i JOIN item_versions v ON v.id=i.current_version_id
			JOIN collections c ON c.id=i.collection_id WHERE c.account_id=$1`, a.ID).Scan(&title)
		if want := "Meeting of " + strings.Split(a.Email, "@")[0]; title != want {
			t.Fatalf("%s archived %q, want %q", a.Email, title, want)
		}
	}
}
