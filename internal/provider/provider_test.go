// SPDX-License-Identifier: AGPL-3.0-only

package provider_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider/mailcowtest"
)

const key = "MCK-RW-0123456789"

func mailcow(t *testing.T, url, k string) provider.Provider {
	t.Helper()
	p, err := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: url, APIKey: k})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func wantKind(t *testing.T, err error, k provider.ErrKind) {
	t.Helper()
	if err == nil || provider.KindOf(err) != k {
		t.Fatalf("want %s error, got %v", k, err)
	}
	if strings.Contains(err.Error(), key) {
		t.Fatal("error contains the API key")
	}
}

func TestMailcowList(t *testing.T) {
	mbs := mailcowtest.Generate(2000, "a.example", "b.example")
	mbs[1].Attributes["shared"] = "1"
	mbs[2].Active, mbs[2].ActiveInt = 2, 2 // login disabled
	m := mailcowtest.New(key, "MCK-RO-1", mbs)
	defer m.Close()

	accs, err := mailcow(t, m.URL+"/SOGo/dav", key).ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(accs) != 2000 {
		t.Fatalf("%d accounts", len(accs))
	}
	a := accs[0]
	if a.Email != "user0000@a.example" || a.Name != "User 0000" || a.Domain != "a.example" || !a.Active || a.Kind != "user" || a.ID != a.Email {
		t.Fatalf("%+v", a)
	}
	if accs[1].Kind != "shared" || accs[2].Active || accs[7].Active {
		t.Fatalf("kind/active mapping: %+v %+v %+v", accs[1], accs[2], accs[7])
	}
	// The read-only key may use get routes.
	if n, err := mailcow(t, m.URL, "MCK-RO-1").Test(context.Background()); err != nil || n != 2000 {
		t.Fatalf("read-only key: %d %v", n, err)
	}
}

func TestMailcowErrors(t *testing.T) {
	m := mailcowtest.New(key, "", nil)
	defer m.Close()
	ctx := context.Background()

	if accs, err := mailcow(t, m.URL, key).ListAccounts(ctx); err != nil || len(accs) != 0 {
		t.Fatalf("empty {}: %v %v", accs, err)
	}
	_, err := mailcow(t, m.URL, "wrong").ListAccounts(ctx)
	wantKind(t, err, provider.ErrUnauthorized)

	m.Set(func(s *mailcowtest.Server) { s.DenyIP = true })
	_, err = mailcow(t, m.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrForbidden)
	if !strings.Contains(err.Error(), "api access denied for ip") {
		t.Fatal(err)
	}

	m.Set(func(s *mailcowtest.Server) { s.DenyIP, s.Error200 = false, "access_denied" })
	_, err = mailcow(t, m.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrForbidden)

	m.Set(func(s *mailcowtest.Server) { s.Error200 = "something odd" })
	_, err = mailcow(t, m.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrUnexpected)

	// Wrong API URL: an HTML page or a 404.
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>login</html>") }))
	defer html.Close()
	_, err = mailcow(t, html.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrUnexpected)
	nf := httptest.NewServer(http.NotFoundHandler())
	defer nf.Close()
	_, err = mailcow(t, nf.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrNotFound)

	// Network error.
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	_, err = mailcow(t, dead.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrNetwork)

	// No key configured.
	if _, err := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: m.URL}); provider.KindOf(err) != provider.ErrNoKey {
		t.Fatal(err)
	}
	if _, err := provider.New(provider.Config{Kind: provider.KindGeneric, BaseURL: m.URL, APIKey: key}); provider.KindOf(err) != provider.ErrNotSupported {
		t.Fatal(err)
	}
}

func TestMailcowTolerantParsing(t *testing.T) {
	body := `[{"username":"a@x.de","name":"A","domain":"x.de","active":"1","attributes":{"shared":1},"future_field":{"x":[1,2]}},
		{"username":"b@x.de","active":true,"active_int":0},{"username":"","name":"skip"},{"username":"A@x.de"}]`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
	defer s.Close()
	accs, err := mailcow(t, s.URL, key).ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(accs) != 2 || !accs[0].Active || accs[0].Kind != "shared" || accs[1].Active || accs[1].Domain != "x.de" {
		t.Fatalf("%+v", accs)
	}
}

// Real Mailcow (2026-11b) answers 200 with an empty body when the key
// header is missing; that must not look like "no mailboxes".
func TestMailcowEmptyBodyIsError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer s.Close()
	if _, err := mailcow(t, s.URL, key).ListAccounts(context.Background()); provider.KindOf(err) != provider.ErrUnauthorized {
		t.Fatalf("got %v", err)
	}
}

func TestSizeLimit(t *testing.T) {
	m := mailcowtest.New(key, "", mailcowtest.Generate(200, "x.example"))
	defer m.Close()
	p, _ := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: m.URL, APIKey: key, MaxResponseBytes: 4096})
	_, err := p.ListAccounts(context.Background())
	wantKind(t, err, provider.ErrUnexpected)
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatal(err)
	}
}

func TestRedirects(t *testing.T) {
	m := mailcowtest.New(key, "", mailcowtest.Generate(3, "x.example"))
	defer m.Close()
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-API-Key") != ""
	}))
	defer other.Close()
	same := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			http.Redirect(w, r, other.URL+"/api/v1/get/mailbox/all", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer same.Close()
	_, err := mailcow(t, same.URL, key).ListAccounts(context.Background())
	wantKind(t, err, provider.ErrUnexpected)
	if leaked || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("redirect to other origin followed (leaked=%v): %v", leaked, err)
	}
	// https -> http downgrade on the same host name is another origin too.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, m.URL+r.URL.Path, http.StatusMovedPermanently) //nolint:gosec // test server: deliberate downgrade redirect
	}))
	defer tlsSrv.Close()
	p, _ := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: tlsSrv.URL, APIKey: key, TLSSkipVerify: true})
	_, err = p.ListAccounts(context.Background())
	wantKind(t, err, provider.ErrUnexpected)
}

func TestTLS(t *testing.T) {
	m := mailcowtest.New(key, "", mailcowtest.Generate(2, "x.example"))
	defer m.Close()
	srv := httptest.NewTLSServer(m.Config.Handler)
	defer srv.Close()
	ctx := context.Background()
	_, err := mailcow(t, srv.URL, key).ListAccounts(ctx)
	wantKind(t, err, provider.ErrTLS)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	p, err := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: srv.URL, APIKey: key, CAPEM: ca})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.Test(ctx); err != nil || n != 2 {
		t.Fatalf("custom CA: %d %v", n, err)
	}
	p, _ = provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: srv.URL, APIKey: key, TLSSkipVerify: true})
	if _, err := p.Test(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.New(provider.Config{Kind: provider.KindMailcow, BaseURL: srv.URL, APIKey: key, CAPEM: "junk"}); provider.KindOf(err) != provider.ErrTLS {
		t.Fatal(err)
	}
}

func TestHelpers(t *testing.T) {
	if got := provider.PrincipalURL(provider.KindMailcow, "a b@x.de"); got != "/SOGo/dav/a%20b@x.de/" {
		t.Fatal(got)
	}
	if provider.PrincipalURL(provider.KindStalwart, "a@x") != "" {
		t.Fatal("stalwart uses discovery")
	}
	if l, err := provider.ServiceLogin(provider.KindStalwart, "a@x.de", "svc@x.de"); err != nil || l != "a@x.de%svc@x.de" {
		t.Fatal(l, err)
	}
	if _, err := provider.ServiceLogin(provider.KindMailcow, "a@x.de", "svc"); provider.KindOf(err) != provider.ErrNotSupported {
		t.Fatal(err)
	}
	for href, skip := range map[string]bool{"/SOGo/dav/a@X.de/Contacts/x.de/": true, "/SOGo/dav/a@x.de/Contacts/personal/": false,
		"/SOGo/dav/a@x.de/Calendar/x.de/": false, "/SOGo/dav/a@x.de/Contacts/y.de/": false} {
		if provider.SkipCollection(provider.KindMailcow, "a@x.de", href) != skip || provider.SkipCollection(provider.KindGeneric, "a@x.de", href) {
			t.Fatal(href)
		}
	}
	if c := provider.Caps(provider.KindMailcow); c.ServiceAccount || !c.ListAccounts || !c.AppPasswords {
		t.Fatal(c)
	}
	for in, want := range map[[2]string]string{
		{"https://mail.x/SOGo/dav", ""}:          "https://mail.x",
		{"https://mail.x", "https://api.x/v2/"}:  "https://api.x/v2",
		{"http://h:8080/dav/", ""}:               "http://h:8080",
		{"https://mail.x", "ftp://x"}:            "error",
		{"https://mail.x", "https://u:p@api.x"}:  "error",
		{"https://mail.x", "https://api.x/?a=b"}: "error",
	} {
		u, err := provider.APIBase(in[0], in[1])
		got := "error"
		if err == nil {
			got = u.String()
		}
		if got != want {
			t.Errorf("%v: %s, want %s", in, got, want)
		}
	}
}

// fakeStalwart serves a JMAP session and x:Account/query+get over n accounts.
func fakeStalwart(t *testing.T, n int, token string, forbid bool) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	h := http.NewServeMux()
	h.HandleFunc("GET /jmap/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"about:blank","status":401,"title":"Unauthorized"}`)
			return
		}
		_, _ = io.WriteString(w, `{"capabilities":{"urn:ietf:params:jmap:core":{"maxObjectsInGet":50}},"apiUrl":"https://internal-host/jmap/",
			"primaryAccounts":{"urn:stalwart:jmap":"acc1"}}`)
	})
	h.HandleFunc("POST /jmap", func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			MethodCalls [][3]json.RawMessage `json:"methodCalls"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if forbid {
			_, _ = io.WriteString(w, `{"methodResponses":[["error",{"type":"forbidden","description":"You are not authorized"},"q"],
				["error",{"type":"forbidden"},"g"]]}`)
			return
		}
		var q struct{ Position, Limit int }
		_ = json.Unmarshal(req.MethodCalls[0][1], &q)
		var ids []string
		var list []string
		for i := q.Position; i < q.Position+q.Limit && i < n; i++ {
			id := strconv.Itoa(i)
			ids = append(ids, `"`+id+`"`)
			typ, perms := "User", `{"@type":"Inherit"}`
			if i == 3 {
				typ = "Group"
			}
			if i == 4 {
				perms = `{"@type":"Merge","enabledPermissions":{},"disabledPermissions":{"authenticate":true}}`
			}
			email := fmt.Sprintf(`"u%d@d%d.test"`, i, i%3)
			if i == 5 {
				email = "null"
			}
			list = append(list, fmt.Sprintf(`{"id":"%s","@type":"%s","name":"u%d","emailAddress":%s,"description":"User %d","permissions":%s}`, id, typ, i, email, i, perms))
		}
		_, _ = fmt.Fprintf(w, `{"methodResponses":[["x:Account/query",{"ids":[%s],"total":%d,"position":%d},"q"],
			["x:Account/get",{"list":[%s],"notFound":[]},"g"]]}`, strings.Join(ids, ","), n, q.Position, strings.Join(list, ","))
	})
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s, &calls
}

func TestStalwartPagination(t *testing.T) {
	s, calls := fakeStalwart(t, 123, "API_tok", false)
	ctx := context.Background()
	p, err := provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: s.URL, APIKey: "API_tok", PageSize: 20})
	if err != nil {
		t.Fatal(err)
	}
	accs, err := p.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(accs) != 122 || *calls != 7 { // one account without address
		t.Fatalf("%d accounts in %d calls", len(accs), *calls)
	}
	if a := accs[0]; a.Email != "u0@d0.test" || a.Name != "User 0" || a.Domain != "d0.test" || !a.Active || a.Kind != "user" || a.ID != "0" {
		t.Fatalf("%+v", a)
	}
	if accs[3].Kind != "group" || accs[4].Active {
		t.Fatalf("%+v %+v", accs[3], accs[4])
	}
	// Default page size follows the server's maxObjectsInGet (50).
	*calls = 0
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: s.URL, APIKey: "API_tok"})
	if _, err := p.ListAccounts(ctx); err != nil || *calls != 3 {
		t.Fatalf("%d calls, %v", *calls, err)
	}
}

func TestStalwartErrors(t *testing.T) {
	ctx := context.Background()
	s, _ := fakeStalwart(t, 3, "API_tok", false)
	p, _ := provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: s.URL, APIKey: "API_wrong"})
	_, err := p.ListAccounts(ctx)
	wantKind(t, err, provider.ErrUnauthorized)

	f, _ := fakeStalwart(t, 3, "API_tok", true)
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: f.URL, APIKey: "API_tok"})
	_, err = p.ListAccounts(ctx)
	wantKind(t, err, provider.ErrForbidden)

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"capabilities":{},"primaryAccounts":{"urn:ietf:params:jmap:mail":"a"}}`)
	}))
	defer old.Close()
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: old.URL, APIKey: "API_tok"})
	_, err = p.ListAccounts(ctx)
	wantKind(t, err, provider.ErrNotSupported)

	// Basic auth form "user:password".
	var got string
	basic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, pw, _ := r.BasicAuth()
		got = u + "|" + pw
		w.WriteHeader(http.StatusForbidden)
	}))
	defer basic.Close()
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: basic.URL, APIKey: "admin:pa:ss"}) //nolint:gosec // test fixture
	_, err = p.ListAccounts(ctx)
	wantKind(t, err, provider.ErrForbidden)
	if got != "admin|pa:ss" {
		t.Fatal(got)
	}
}
