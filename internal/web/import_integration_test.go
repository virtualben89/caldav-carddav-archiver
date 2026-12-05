// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider/mailcowtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

var wizardRE = regexp.MustCompile(`/admin/import/(\d+)/`)

//nolint:gosec // throwaway test credentials
const (
	apiKey   = "MCK-RW-Secret-Key-0123456789"
	alicePW  = "Alice-App-Password-4711"
	wrongPW  = "Wrong-App-Password-0815"
	davUser  = "alice@a.example"
	svcInput = "never-used-svc"
)

func TestImportWizardMailcow(t *testing.T) {
	e := newEnv(t)
	logs := &syncBuf{}
	e.srv.opts.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.srv.opts.Syncer = syncer.New(e.st, e.box, syncer.Options{Logger: e.srv.opts.Logger})
	_, secret := e.createUser("root", store.RoleAdmin, true)
	e.createUser("bob", store.RoleUser, false)
	c := e.client()
	c.loginTOTP("root", secret)
	ctx := context.Background()

	d := davtest.New(davUser, alicePW)
	defer d.Close()
	d.AddCollection(&davtest.Collection{Href: "/dav/cal/work/", Kind: "calendar", Comps: []string{"VEVENT"}})
	d.AddCollection(&davtest.Collection{Href: "/dav/card/contacts/", Kind: "addressbook"})
	mbs := mailcowtest.Generate(2000, "a.example", "b.example")
	mbs[0] = mailcowtest.NewMailbox("alice", "a.example", "Alice <Admin>")
	mbs[1] = mailcowtest.NewMailbox("bob", "a.example", "Bob")
	mbs[2] = mailcowtest.NewMailbox("carol", "a.example", "Carol")
	mc := mailcowtest.New(apiKey, "", mbs)
	defer mc.Close()

	var bodies []string
	keep := func(r resp) resp { bodies = append(bodies, r.body); return r }

	// Step 1: server with API URL override (DAV and API on different origins here).
	r := keep(c.post("/admin/servers/new", "/admin/servers/new", url.Values{"name": {"mc"}, "kind": {"mailcow"},
		"base_url": {d.URL}, "api_url": {mc.URL}}))
	if !strings.HasPrefix(r.path, "/admin/servers/") {
		t.Fatalf("server: %s %d", r.path, r.code)
	}
	srvPage := r.path
	if !strings.Contains(r.body, "no supported service-account mode") {
		t.Fatal("mailcow service-account explanation missing")
	}
	if r := keep(c.post(srvPage, srvPage+"/api-key", url.Values{"api_key": {apiKey}})); !strings.Contains(r.body, "API key stored") {
		t.Fatal("API key not stored")
	}
	// Mailcow cannot get a service account... the store would accept it, the UI never offers it.
	r = keep(c.post(srvPage, srvPage+"/test-api", nil))
	if !strings.Contains(r.body, "API reachable: 2000 accounts listed.") {
		t.Fatalf("test API: %s", r.body)
	}
	mc.Set(func(s *mailcowtest.Server) { s.DenyIP = true })
	if r := keep(c.post(srvPage, srvPage+"/test-api", nil)); !strings.Contains(r.body, "IP is not allowed") || !strings.Contains(r.body, "api access denied for ip") {
		t.Fatal("IP allow-list error not shown")
	}
	mc.Set(func(s *mailcowtest.Server) { s.DenyIP = false })

	// Step 2: listing with paging and filters.
	srvID := strings.TrimPrefix(srvPage, "/admin/servers/")
	r = keep(c.post("/admin/import", "/admin/import", url.Values{"server_id": {srvID}}))
	m := wizardRE.FindStringSubmatch(r.path + "/")
	if m == nil || !strings.Contains(r.body, "Accounts on the server: 2000 · already archived: 0 · selected: 0") || !strings.Contains(r.body, "Page 1 of 40") {
		t.Fatalf("step 2: %s", r.path)
	}
	wiz := "/admin/import/" + m[1]
	if strings.Contains(r.body, "Alice <Admin>") || !strings.Contains(r.body, "Alice &lt;Admin&gt;") {
		t.Fatal("remote name not escaped")
	}
	step2 := func(form url.Values) resp {
		return keep(c.post(wiz+"/accounts", wiz+"/accounts", form))
	}
	if !strings.Contains(r.body, `<button class="btn" type="submit" name="action" value="continue">Continue</button>`) {
		t.Fatal("continue button must look inactive without selection")
	}
	if r = step2(url.Values{"action": {"continue"}}); r.path != wiz+"/accounts" || !strings.Contains(r.body, "Select at least one account") {
		t.Fatalf("empty continue: %s", r.path)
	}
	r = step2(url.Values{"q": {"user0100"}, "action": {"filter"}})
	if !strings.Contains(r.body, "1 account matches") || !strings.Contains(r.body, "user0100@a.example") {
		t.Fatal("filter")
	}
	r = step2(url.Values{"domain": {"b.example"}, "action": {"next"}})
	if !strings.Contains(r.body, "Page 2 of 20") {
		t.Fatal("domain filter / paging")
	}
	// Select alice, bob, carol on page 1, then continue.
	r = step2(url.Values{"shown": {davUser, "bob@a.example", "carol@a.example"}, "sel": {davUser, "bob@a.example", "carol@a.example", "evil@x"},
		"action": {"continue"}})
	if r.path != wiz+"/auth" {
		t.Fatalf("continue: %s", r.path)
	}
	if !strings.Contains(r.body, `name="pw:alice@a.example"`) || !strings.Contains(r.body, "Not available for Mailcow") ||
		!strings.Contains(r.body, `value="service_account" disabled`) || strings.Contains(r.body, "evil@x") ||
		!strings.Contains(r.body, `class="app-pw"`) {
		t.Fatal("step 3 form")
	}

	// Service-account mode is refused for Mailcow even when forged.
	if r := keep(c.post(wiz+"/auth", wiz+"/auth", url.Values{"auth_mode": {"service_account"}, "pw:alice@a.example": {svcInput}})); r.code != 422 {
		t.Fatalf("forged service mode: %d", r.code)
	}
	// Step 3 -> 4: alice ok, bob wrong password (created disabled), carol skipped.
	r = keep(c.post(wiz+"/auth", wiz+"/auth", url.Values{"auth_mode": {"app_password"}, "pw:alice@a.example": {alicePW},
		"pw:bob@a.example": {wrongPW}, "interval": {"2h"}, "user_id": {"2"}, "disable_failed": {"1"}}))
	if r.path != wiz+"/done" {
		t.Fatalf("step 4: %s %d", r.path, r.code)
	}
	for _, want := range []string{"Created, connection OK", "Created, test failed", "Login rejected", "Skipped (no password)",
		"1 account was skipped"} {
		if !strings.Contains(r.body, want) {
			t.Errorf("step 4 lacks %q", want)
		}
	}
	accs, _ := e.st.ListAccounts(ctx)
	if len(accs) != 2 {
		t.Fatalf("%d accounts", len(accs))
	}
	for _, a := range accs {
		ok := strings.EqualFold(a.Email, davUser)
		if a.Enabled != ok || a.ImportSource != "provider" || a.PrincipalURL != "/SOGo/dav/"+a.Email+"/" || a.SyncInterval.Hours() != 2 {
			t.Errorf("%+v", a)
		}
		if ids, _ := e.st.AccountUserIDs(ctx, a.ID); len(ids) != 1 {
			t.Error("bob not assigned")
		}
	}
	if s, _ := accs[0].Secret(e.box); s != alicePW {
		t.Fatal("app password not stored encrypted under the account")
	}
	if r := keep(c.post(wiz+"/done", wiz+"/sync", nil)); r.path != wiz+"/done" || auditCount(t, e.st, "sync.trigger") != 1 {
		t.Fatalf("sync now: %s", r.path)
	}

	// Idempotent: archived accounts are marked and cannot be selected again.
	r = keep(c.post(srvPage, srvPage+"/discover", nil))
	m = wizardRE.FindStringSubmatch(r.path + "/")
	wiz2 := "/admin/import/" + m[1]
	if !strings.Contains(r.body, "already archived: 2") || strings.Contains(r.body, `value="alice@a.example"`) {
		t.Fatal("discover: archived accounts selectable")
	}
	r = keep(c.post(wiz2+"/accounts", wiz2+"/accounts", url.Values{"shown": {davUser}, "sel": {davUser}, "action": {"continue"}}))
	if !strings.Contains(r.body, "Select at least one account") {
		t.Fatal("duplicate import not refused")
	}
	if accs, _ := e.st.ListAccounts(ctx); len(accs) != 2 {
		t.Fatal("duplicate import created accounts")
	}

	// Removed accounts: alice disappears remotely, bob becomes inactive.
	mc.Set(func(s *mailcowtest.Server) {
		s.Mailboxes = s.Mailboxes[1:]
		s.Mailboxes[0].Active, s.Mailboxes[0].ActiveInt = 0, 0
	})
	r = keep(c.post(srvPage, srvPage+"/removed", nil))
	if !strings.Contains(r.body, "2 archived accounts no longer exist or are inactive") || !strings.Contains(r.body, "no longer exists") {
		t.Fatal("removed check")
	}
	if accs, _ := e.st.ListAccounts(ctx); len(accs) != 2 || !accs[0].Enabled {
		t.Fatal("removed check changed accounts")
	}

	// Another admin session cannot use this wizard; expired wizards send back to step 1.
	_, secret2 := e.createUser("root2", store.RoleAdmin, true)
	c2 := e.client()
	c2.loginTOTP("root2", secret2)
	if r := c2.get(wiz2 + "/accounts"); r.path != "/admin/import" || !strings.Contains(r.body, "import session expired") {
		t.Fatalf("foreign wizard: %s", r.path)
	}
	if _, err := e.st.Pool.Exec(ctx, `UPDATE import_wizards SET expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if r := c.get(wiz2 + "/auth"); r.path != "/admin/import" {
		t.Fatalf("expired wizard: %s", r.path)
	}

	// CSRF: wizard POSTs without token are rejected.
	if r := c.do(http.MethodPost, "/admin/import", url.Values{"server_id": {srvID}}, nil); r.code != 403 {
		t.Fatalf("no CSRF: %d", r.code)
	}

	// Secrets never appear in pages or logs.
	all := strings.Join(bodies, "\n") + c.get(srvPage).body + c.get("/admin/accounts").body
	for _, sec := range []string{apiKey, alicePW, wrongPW, svcInput} {
		if strings.Contains(all, sec) {
			t.Errorf("secret %q rendered", sec)
		}
		if strings.Contains(logs.String(), sec) {
			t.Errorf("secret %q logged", sec)
		}
	}
	var details string
	_ = e.st.Pool.QueryRow(ctx, `SELECT string_agg(details::text, ' ') FROM audit_log`).Scan(&details)
	for _, sec := range []string{apiKey, alicePW, wrongPW} {
		if strings.Contains(details, sec) {
			t.Errorf("secret %q in audit log", sec)
		}
	}
	for _, a := range []string{"server.api_key_set", "provider.list", "provider.import", "account.create", "account.disable"} {
		if auditCount(t, e.st, a) == 0 {
			t.Errorf("%s not audited", a)
		}
	}
}
