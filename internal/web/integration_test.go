// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

const testPassword = "correct horse battery staple"

type env struct {
	t   *testing.T
	st  *store.Store
	box *secrets.Box
	srv *Server
	ts  *httptest.Server

	mu    sync.Mutex
	clock time.Time
}

type stubSyncer struct{}

func (stubSyncer) Client(store.Account, store.Server) (*dav.Client, error) {
	return nil, fmt.Errorf("stub: no DAV in this test")
}
func (stubSyncer) Running(context.Context, int64) (bool, error) { return false, nil }

func newEnv(t *testing.T) *env {
	t.Helper()
	old := auth.Current
	auth.Current = auth.Params{Memory: 64, Time: 1, Threads: 1} // fast hashes; rehash logic covered in unit tests
	t.Cleanup(func() { auth.Current = old })

	pool := dbtest.Pool(t)
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: &store.Store{Pool: pool}, box: box, clock: time.Now()}
	sched := &scheduler.Scheduler{Sync: func(context.Context, int64) error { return nil }}
	e.srv, err = New(Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Store: e.st, Box: box, Syncer: stubSyncer{}, Scheduler: sched,
		InstanceName: "Test Archive", SyncInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.now = func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.clock }
	e.srv.onMissing = func(lang, key string) { t.Errorf("missing translation %s:%s", lang, key) }
	e.ts = httptest.NewServer(e.srv.Handler())
	t.Cleanup(e.ts.Close)
	return e
}

// tick advances the TOTP clock by one step, so each login gets a fresh code.
func (e *env) tick() {
	e.mu.Lock()
	e.clock = e.clock.Add(auth.TOTPPeriod * time.Second)
	e.mu.Unlock()
}

func (e *env) code(secret []byte) string {
	return auth.TOTPCode(secret, auth.TOTPStep(e.srv.now()))
}

func (e *env) createUser(username, role string, totp bool) (int64, []byte) {
	e.t.Helper()
	ctx := context.Background()
	h, err := auth.HashPassword(testPassword)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := e.st.CreateUser(ctx, "test", store.User{Username: username, Role: role, PasswordHash: h})
	if err != nil {
		e.t.Fatal(err)
	}
	if !totp {
		return id, nil
	}
	secret, _ := auth.NewTOTPSecret()
	if err := e.st.SetPendingTOTP(ctx, e.box, id, secret); err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.EnableTOTP(ctx, "test", id, 0, [][]byte{auth.HashRecoveryCode("aaaa-bbbb-cccc-dddd")}); err != nil {
		e.t.Fatal(err)
	}
	return id, secret
}

type client struct {
	e *env
	c *http.Client
}

func (e *env) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, c: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

type resp struct {
	code int
	path string // final path after redirects
	body string
	hdr  http.Header
}

func (c *client) do(method, path string, form url.Values, hdr map[string]string) resp {
	c.e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.e.ts.URL+path, body)
	if err != nil {
		c.e.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r, err := c.c.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return resp{code: r.StatusCode, path: r.Request.URL.Path, body: string(b), hdr: r.Header}
}

func (c *client) get(path string) resp { return c.do(http.MethodGet, path, nil, nil) }

var csrfRE = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

// post sends a form with the CSRF token taken from the given page.
func (c *client) post(page, path string, form url.Values) resp {
	c.e.t.Helper()
	m := csrfRE.FindStringSubmatch(c.get(page).body)
	if m == nil {
		c.e.t.Fatalf("no CSRF token on %s", page)
	}
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", m[1])
	return c.do(http.MethodPost, path, form, nil)
}

func (c *client) login(username string) resp {
	return c.do(http.MethodPost, "/login", url.Values{"username": {username}, "password": {testPassword}}, nil)
}

// loginTOTP logs in a user with enabled TOTP using a fresh time step.
func (c *client) loginTOTP(username string, secret []byte) {
	c.e.t.Helper()
	if r := c.login(username); r.path != "/login/2fa" {
		c.e.t.Fatalf("login %s: ended at %s (%d)", username, r.path, r.code)
	}
	c.e.tick()
	if r := c.post("/login/2fa", "/login/2fa", url.Values{"code": {c.e.code(secret)}}); r.path != "/" || r.code != 200 {
		c.e.t.Fatalf("2fa %s: ended at %s (%d)", username, r.path, r.code)
	}
}

func (c *client) cookie() string {
	u, _ := url.Parse(c.e.ts.URL)
	for _, ck := range c.c.Jar.Cookies(u) {
		if ck.Name == "cca_session" {
			return ck.Value
		}
	}
	return ""
}

func auditCount(t *testing.T, st *store.Store, action string) int {
	var n int
	if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action=$1`, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var secretRE = regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`)
var codeRE = regexp.MustCompile(`<li><code>([a-z2-9-]{19})</code></li>`)

func TestAdminForcedEnrollmentAndLogin(t *testing.T) {
	e := newEnv(t)
	e.createUser("Admin", store.RoleAdmin, false)
	c := e.client()

	// Unauthenticated: redirected to login.
	if r := c.get("/archive"); r.path != "/login" {
		t.Fatalf("anonymous: %s", r.path)
	}
	// Wrong password: generic error, same for unknown users.
	bad := c.do(http.MethodPost, "/login", url.Values{"username": {"admin"}, "password": {"wrong password!!"}}, nil)
	unknown := c.do(http.MethodPost, "/login", url.Values{"username": {"nobody"}, "password": {"wrong password!!"}}, nil)
	if bad.code != 401 || unknown.code != 401 || !strings.Contains(bad.body, "Invalid username or password") ||
		!strings.Contains(unknown.body, "Invalid username or password") {
		t.Fatalf("login failure: %d %d", bad.code, unknown.code)
	}

	// Password OK (case-insensitive username), no TOTP yet: forced enrollment before anything else.
	r := c.login("ADMIN")
	if r.path != "/setup/2fa" || !strings.Contains(r.body, "required for your account") {
		t.Fatalf("expected forced enrollment, got %s", r.path)
	}
	for _, p := range []string{"/", "/archive", "/admin/users", "/profile"} {
		if r := c.get(p); r.path != "/setup/2fa" {
			t.Fatalf("%s reachable before enrollment (%s)", p, r.path)
		}
	}
	m := secretRE.FindStringSubmatch(r.body)
	if m == nil || !strings.Contains(r.body, `<svg class="qr"`) {
		t.Fatal("no secret/QR on enrollment page")
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	if r := c.post("/setup/2fa", "/setup/2fa", url.Values{"code": {"000000"}}); r.code != 422 {
		t.Fatalf("wrong enrollment code: %d", r.code)
	}
	before := c.cookie()
	r = c.post("/setup/2fa", "/setup/2fa", url.Values{"code": {e.code(secret)}})
	codes := codeRE.FindAllStringSubmatch(r.body, -1)
	if r.code != 200 || len(codes) != auth.RecoveryCodeCount {
		t.Fatalf("enrollment: %d, %d codes", r.code, len(codes))
	}
	if c.cookie() == before || c.cookie() == "" {
		t.Fatal("session id not rotated after enrollment")
	}
	if r := c.get("/"); r.code != 200 || r.path != "/" || !strings.Contains(r.body, "Scheduler") {
		t.Fatalf("dashboard: %d %s", r.code, r.path)
	}
	if auditCount(t, e.st, "user.2fa_enroll") != 1 {
		t.Fatal("enrollment not audited")
	}

	// Logout, then the second factor is required.
	c.post("/", "/logout", nil)
	if r := c.get("/"); r.path != "/login" {
		t.Fatal("still logged in after logout")
	}
	if r := c.login("admin"); r.path != "/login/2fa" {
		t.Fatalf("expected TOTP step, got %s", r.path)
	}
	if r := c.get("/archive"); r.path != "/login/2fa" {
		t.Fatal("archive reachable in pending_2fa state")
	}
	// The enrollment code's step is used: replay is rejected.
	if r := c.post("/login/2fa", "/login/2fa", url.Values{"code": {e.code(secret)}}); r.code != 401 {
		t.Fatalf("replayed code accepted: %d", r.code)
	}
	e.tick()
	code := e.code(secret)
	if r := c.post("/login/2fa", "/login/2fa", url.Values{"code": {code}}); r.path != "/" {
		t.Fatalf("TOTP login: %s", r.path)
	}

	// Recovery codes: single use.
	c2 := e.client()
	c2.login("admin")
	if r := c2.post("/login/2fa", "/login/2fa", url.Values{"code": {code}}); r.code != 401 {
		t.Fatal("same TOTP step accepted twice")
	}
	rc := strings.ToUpper(codes[0][1])
	if r := c2.post("/login/2fa", "/login/2fa", url.Values{"code": {rc}}); r.path != "/" {
		t.Fatalf("recovery code login: %s", r.path)
	}
	c3 := e.client()
	c3.login("admin")
	if r := c3.post("/login/2fa", "/login/2fa", url.Values{"code": {codes[0][1]}}); r.code != 401 {
		t.Fatal("recovery code reused")
	}
	if auditCount(t, e.st, "user.recovery_code_used") != 1 || auditCount(t, e.st, "login.success") < 2 ||
		auditCount(t, e.st, "login.failure") < 4 || auditCount(t, e.st, "logout") != 1 {
		t.Fatal("login events not audited")
	}
	if left, _ := e.st.RecoveryCodesLeft(context.Background(), 1); left != auth.RecoveryCodeCount-1 {
		t.Fatalf("codes left %d", left)
	}
}

// seed creates two accounts with one collection and one item (two versions) each.
type seeded struct {
	acc, col, item, v1, v2 [2]int64
}

func (e *env) seed() seeded {
	e.t.Helper()
	ctx := context.Background()
	srvID, err := e.st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "s", BaseURL: "https://dav.example"})
	if err != nil {
		e.t.Fatal(err)
	}
	var s seeded
	for i, email := range []string{"alice@example.com", "bob@example.com"} {
		if s.acc[i], err = e.st.CreateAccount(ctx, "test", e.box, store.Account{ServerID: srvID, Email: email, AuthMode: "app_password", Username: email}, "pw"); err != nil {
			e.t.Fatal(err)
		}
		if s.col[i], err = e.st.UpsertCollection(ctx, s.acc[i], store.RemoteCollection{Kind: "calendar", Href: "/cal/", DisplayName: "Cal " + email}); err != nil {
			e.t.Fatal(err)
		}
		for n, summary := range []string{"Secret meeting " + email, "Moved meeting " + email} {
			raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:u1\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			if _, err := e.st.StoreBatch(ctx, s.col[i], []store.Fetched{{Href: "/cal/1.ics", ETag: fmt.Sprint(n), Data: []byte(raw)}}); err != nil {
				e.t.Fatal(err)
			}
		}
		if err := e.st.Pool.QueryRow(ctx, `SELECT i.id, min(v.id), max(v.id) FROM items i JOIN item_versions v ON v.item_id=i.id
			WHERE i.collection_id=$1 GROUP BY i.id`, s.col[i]).Scan(&s.item[i], &s.v1[i], &s.v2[i]); err != nil {
			e.t.Fatal(err)
		}
	}
	return s
}

func TestRBACMatrix(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	uid, _ := e.createUser("carol", store.RoleUser, false)
	if err := e.st.SetUserAccounts(context.Background(), "test", uid, []int64{s.acc[0]}); err != nil {
		t.Fatal(err)
	}
	c := e.client()
	if r := c.login("carol"); r.path != "/" || r.code != 200 {
		t.Fatalf("user login: %s %d", r.path, r.code)
	}
	if r := c.get("/"); !strings.Contains(r.body, "alice@example.com") || strings.Contains(r.body, "bob@example.com") {
		t.Fatal("dashboard leaks or misses accounts")
	}
	if r := c.get("/archive"); strings.Contains(r.body, "bob@example.com") {
		t.Fatal("archive list leaks foreign account")
	}

	own, foreign := 0, 1
	pages := func(i int) []string {
		return []string{
			fmt.Sprintf("/archive/accounts/%d", s.acc[i]),
			fmt.Sprintf("/archive/collections/%d", s.col[i]),
			fmt.Sprintf("/archive/collections/%d?deleted=1&kind=event&q=meeting", s.col[i]),
			fmt.Sprintf("/archive/items/%d", s.item[i]),
			fmt.Sprintf("/archive/items/%d?v=%d", s.item[i], s.v1[i]),
			fmt.Sprintf("/archive/items/%d?a=%d&b=%d", s.item[i], s.v1[i], s.v2[i]),
			fmt.Sprintf("/archive/versions/%d/download", s.v1[i]),
		}
	}
	for _, p := range pages(own) {
		if r := c.get(p); r.code != 200 {
			t.Errorf("own %s: %d", p, r.code)
		}
	}
	for _, p := range pages(foreign) {
		if r := c.get(p); r.code != 404 || strings.Contains(r.body, "bob@example.com") {
			t.Errorf("foreign %s: %d", p, r.code)
		}
	}
	// Mixing an own item with a foreign version must not work either.
	for _, p := range []string{
		fmt.Sprintf("/archive/items/%d?v=%d", s.item[own], s.v1[foreign]),
		fmt.Sprintf("/archive/items/%d?a=%d&b=%d", s.item[own], s.v1[own], s.v2[foreign]),
		"/archive/items/999999", "/archive/accounts/abc",
	} {
		if r := c.get(p); r.code != 404 {
			t.Errorf("%s: %d", p, r.code)
		}
	}
	// Download: content type and safe filename.
	r := c.get(fmt.Sprintf("/archive/versions/%d/download", s.v1[own]))
	if r.hdr.Get("Content-Type") != "text/calendar; charset=utf-8" ||
		!strings.HasPrefix(r.hdr.Get("Content-Disposition"), fmt.Sprintf(`attachment; filename="event-%d-v1.ics"`, s.item[own])) ||
		!strings.Contains(r.body, "Secret meeting alice") {
		t.Fatalf("download: %v", r.hdr)
	}
	// Diff is rendered escaped.
	if r := c.get(pages(own)[5]); !strings.Contains(r.body, `class="d del">- SUMMARY:Secret meeting`) {
		t.Fatal("diff missing")
	}

	// Admin pages: 403 for GET and POST.
	for _, p := range []string{"/admin/users", "/admin/users/new", fmt.Sprintf("/admin/users/%d", uid), "/admin/accounts",
		fmt.Sprintf("/admin/accounts/%d", s.acc[own]), fmt.Sprintf("/admin/accounts/%d/status", s.acc[own]), "/admin/servers",
		"/admin/servers/new", "/admin/settings", "/admin/servers/1", "/admin/import", "/admin/import?server=1",
		"/admin/import/1/accounts", "/admin/import/1/auth", "/admin/import/1/done",
		"/admin/guards", "/admin/notifications", "/admin/notifications/new", "/admin/notifications/1", "/admin/audit", "/admin/audit.csv",
		"/admin/restore", "/admin/restore/1", "/admin/restore/1/progress", fmt.Sprintf("/admin/restore/new?item=%d", s.item[own]),
		fmt.Sprintf("/admin/restore/new?collection=%d", s.col[own]), fmt.Sprintf("/admin/restore/new?version=%d", s.v1[own])} {
		if r := c.get(p); r.code != 403 {
			t.Errorf("GET %s: %d", p, r.code)
		}
	}
	for _, p := range []string{"/admin/users/new", fmt.Sprintf("/admin/users/%d", uid), fmt.Sprintf("/admin/accounts/%d/sync", s.acc[own]),
		fmt.Sprintf("/admin/accounts/%d/access", s.acc[foreign]), fmt.Sprintf("/admin/users/%d/access", uid), "/admin/settings",
		"/admin/servers/new", fmt.Sprintf("/admin/accounts/%d/secret", s.acc[own]),
		"/admin/servers/1/api-key", "/admin/servers/1/service-account", "/admin/servers/1/test-api", "/admin/servers/1/discover",
		"/admin/servers/1/removed", "/admin/import", "/admin/import/1/accounts", "/admin/import/1/auth", "/admin/import/1/sync",
		"/admin/import/1/retest", "/admin/accounts/retest", fmt.Sprintf("/admin/accounts/%d/purge", s.acc[own]),
		fmt.Sprintf("/admin/accounts/%d/retention", s.acc[own]), fmt.Sprintf("/admin/accounts/%d/auth", s.acc[own]),
		"/admin/guards/1/apply", "/admin/guards/1/keep", "/admin/notifications/new", "/admin/notifications/settings", "/admin/notifications/1/test",
		"/admin/restore/preview", "/admin/restore/start", "/admin/restore/1/cancel",
		fmt.Sprintf("/admin/accounts/%d/restore-credential", s.acc[own]), fmt.Sprintf("/admin/accounts/%d/restore-test", s.acc[own])} {
		if r := c.post("/profile", p, url.Values{"role": {"admin"}, "account_id": {fmt.Sprint(s.acc[foreign])}}); r.code != 403 {
			t.Errorf("POST %s: %d", p, r.code)
		}
	}
	if ids, _ := e.st.UserAccountIDs(context.Background(), uid); len(ids) != 1 {
		t.Fatal("user changed own assignments")
	}
	if u, _ := e.st.GetUser(context.Background(), uid); u.Role != store.RoleUser {
		t.Fatal("user escalated role")
	}
	// Sessions of other users cannot be revoked.
	other := e.client()
	_, rootSecret := e.createUser("root", store.RoleAdmin, true)
	other.loginTOTP("root", rootSecret)
	var foreignSession string
	_ = e.st.Pool.QueryRow(context.Background(), `SELECT encode(s.id,'hex') FROM sessions s JOIN users u ON u.id=s.user_id WHERE u.username='root'`).Scan(&foreignSession)
	if r := c.post("/profile", "/profile/sessions/revoke", url.Values{"id": {foreignSession}}); r.code != 404 {
		t.Fatalf("foreign session revoke: %d", r.code)
	}
	if r := other.get("/"); r.path != "/" {
		t.Fatal("foreign session was revoked")
	}
}

func TestSearchAndExportRBAC(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	uid, _ := e.createUser("carol", store.RoleUser, false)
	if err := e.st.SetUserAccounts(context.Background(), "test", uid, []int64{s.acc[0]}); err != nil {
		t.Fatal(err)
	}
	c := e.client()
	c.login("carol")
	own, foreign := 0, 1

	// Search: own hits only, whatever the filters claim.
	if r := c.get("/search?q=meeting"); r.code != 200 || !strings.Contains(r.body, "Moved <mark>meeting</mark> alice") ||
		strings.Contains(r.body, "bob@example.com") {
		t.Fatalf("search own: %d", r.code)
	}
	for _, p := range []string{
		fmt.Sprintf("/search?q=meeting&account=%d", s.acc[foreign]),
		fmt.Sprintf("/search?q=meeting&collection=%d", s.col[foreign]),
		fmt.Sprintf("/search?q=secret&scope=all&deleted=1&account=%d", s.acc[foreign]),
		fmt.Sprintf("/search?collection=%d&scope=all&deleted=1", s.col[foreign]),
		"/search?q=bob",
		fmt.Sprintf("/search/collections?account=%d", s.acc[foreign]),
		"/search/collections",
		"/export",
	} {
		if r := c.get(p); r.code != 200 || strings.Contains(r.body, "bob@example.com") || strings.Contains(r.body, "Cal bob") {
			t.Errorf("%s: %d or leaks foreign data", p, r.code)
		}
	}
	// All-versions scope links to the matched old version.
	r := c.get("/search?q=secret&scope=all")
	if !strings.Contains(r.body, fmt.Sprintf(`href="/archive/items/%d?v=%d"`, s.item[own], s.v1[own])) || !strings.Contains(r.body, "matched in version 1 of 2") {
		t.Fatal("all-versions link missing")
	}
	if r := c.get("/search?q=" + strings.Repeat("x", 257)); r.code != 422 {
		t.Fatalf("long query: %d", r.code)
	}
	if r := c.get("/search?q=x&from=2026-13-45"); r.code != 422 {
		t.Fatalf("bad date: %d", r.code)
	}
	// htmx options for the own account only list its collections.
	if r := c.get(fmt.Sprintf("/search/collections?account=%d", s.acc[own])); !strings.Contains(r.body, "Cal alice") || strings.Contains(r.body, "<html") {
		t.Fatal("collection options fragment")
	}

	// Export: own account and collection stream a ZIP; foreign ones are 404.
	r = c.post("/export", "/export", url.Values{"account": {fmt.Sprint(s.acc[own])}})
	if r.code != 200 || r.hdr.Get("Content-Type") != "application/zip" || !strings.HasPrefix(r.body, "PK") ||
		!regexp.MustCompile(`^attachment; filename="cca-alice@example.com-all-\d{8}-\d{4}\.zip"; filename\*=UTF-8''cca-alice%40example.com-all-`).
			MatchString(r.hdr.Get("Content-Disposition")) {
		t.Fatalf("export own: %d %v", r.code, r.hdr)
	}
	r = c.post("/export", "/export", url.Values{"collection": {fmt.Sprint(s.col[own])}, "at": {"2020-01-01T00:00"}, "include_deleted": {"1"}})
	if r.code != 200 || !strings.Contains(r.hdr.Get("Content-Disposition"), "-Cal_alice@example.com-20200101-0000.zip") {
		t.Fatalf("export collection: %d %v", r.code, r.hdr)
	}
	for _, form := range []url.Values{
		{"account": {fmt.Sprint(s.acc[foreign])}},
		{"collection": {fmt.Sprint(s.col[foreign])}},
		{"account": {fmt.Sprint(s.acc[own])}, "collection": {fmt.Sprint(s.col[foreign])}}, // collection decides the account
		{"account": {"999999"}},
	} {
		if r := c.post("/export", "/export", form); r.code != 404 || r.hdr.Get("Content-Type") == "application/zip" {
			t.Errorf("export %v: %d", form, r.code)
		}
	}
	if r := c.post("/export", "/export", url.Values{}); r.code != 422 {
		t.Fatalf("export without scope: %d", r.code)
	}
	if r := c.post("/export", "/export", url.Values{"account": {fmt.Sprint(s.acc[own])}, "at": {"yesterday"}}); r.code != 422 {
		t.Fatalf("export bad time: %d", r.code)
	}
	if n := auditCount(t, e.st, "export"); n != 2 {
		t.Fatalf("export audit entries: %d", n)
	}
	var details string
	_ = e.st.Pool.QueryRow(context.Background(), `SELECT details::text FROM audit_log WHERE action='export' AND target_type='collection'`).Scan(&details)
	if !strings.Contains(details, `"at": "2020-01-01T00:00:00Z"`) || !strings.Contains(details, `"include_deleted": true`) ||
		!strings.Contains(details, `"items": 0`) {
		t.Fatalf("audit details: %s", details)
	}

	// CSRF: no token / forged token / GET never exports.
	form := url.Values{"account": {fmt.Sprint(s.acc[own])}}
	if r := c.do(http.MethodPost, "/export", form, nil); r.code != 403 {
		t.Fatalf("export without CSRF token: %d", r.code)
	}
	form.Set("csrf_token", "forged")
	if r := c.do(http.MethodPost, "/export", form, nil); r.code != 403 {
		t.Fatalf("export with forged token: %d", r.code)
	}
	if r := c.get(fmt.Sprintf("/export?account=%d", s.acc[own])); r.hdr.Get("Content-Type") == "application/zip" {
		t.Fatal("GET exported")
	}

	// Concurrency limit: with all slots taken the next export gets a localized 429.
	for range cap(e.srv.exportSem) {
		e.srv.exportSem <- struct{}{}
	}
	r = c.post("/export", "/export", url.Values{"account": {fmt.Sprint(s.acc[own])}})
	if r.code != 429 || !strings.Contains(r.body, "Too many exports") {
		t.Fatalf("concurrency limit: %d", r.code)
	}
	for range cap(e.srv.exportSem) {
		<-e.srv.exportSem
	}
	if auditCount(t, e.st, "export") != 2 {
		t.Fatal("rejected exports were audited as exports")
	}

	// Admin sees everything in search.
	_, adminSecret := e.createUser("admin2", store.RoleAdmin, true)
	a := e.client()
	a.loginTOTP("admin2", adminSecret)
	if r := a.get("/search?q=meeting"); !strings.Contains(r.body, "bob@example.com") || !strings.Contains(r.body, "alice@example.com") {
		t.Fatal("admin search incomplete")
	}
	if r := a.post("/export", "/export", url.Values{"account": {fmt.Sprint(s.acc[foreign])}}); r.code != 200 {
		t.Fatalf("admin export: %d", r.code)
	}
}

func TestAdminUserManagementAndLastAdmin(t *testing.T) {
	e := newEnv(t)
	adminID, secret := e.createUser("root", store.RoleAdmin, true)
	c := e.client()
	c.loginTOTP("root", secret)
	self := fmt.Sprintf("/admin/users/%d", adminID)

	// The only admin cannot demote, disable or delete themselves.
	if r := c.post(self, self, url.Values{"role": {"user"}}); r.code != 422 || !strings.Contains(r.body, "last active administrator") {
		t.Fatalf("demote last admin: %d", r.code)
	}
	if r := c.post(self, self+"/disable", nil); !strings.Contains(r.body, "own account") {
		t.Fatal("self disable not refused")
	}
	if r := c.post(self, self+"/delete", nil); !strings.Contains(r.body, "own account") {
		t.Fatal("self delete not refused")
	}
	if err := e.st.DeleteUser(context.Background(), "test", adminID); err == nil {
		t.Fatal("store deleted the last admin")
	}

	// Create a user with a temporary password; they must change it first.
	r := c.post("/admin/users/new", "/admin/users/new", url.Values{"username": {"dave"}, "role": {"user"}, "password": {testPassword}, "language": {"de"}})
	if !strings.Contains(r.path, "/admin/users/") || r.code != 200 {
		t.Fatalf("create user: %s %d", r.path, r.code)
	}
	if r := c.post("/admin/users/new", "/admin/users/new", url.Values{"username": {"DAVE"}, "role": {"user"}, "password": {testPassword}}); r.code != 422 {
		t.Fatalf("duplicate username (case-insensitive): %d", r.code)
	}
	if r := c.post("/admin/users/new", "/admin/users/new", url.Values{"username": {"eve"}, "role": {"user"}, "password": {"short"}}); r.code != 422 {
		t.Fatalf("short password: %d", r.code)
	}
	dave, _ := e.st.GetUserByUsername(context.Background(), "dave")
	d := e.client()
	if r := d.login("dave"); r.path != "/password" || !strings.Contains(r.body, "Passwort") {
		t.Fatalf("forced password change (German): %s", r.path)
	}
	if r := d.get("/archive"); r.path != "/password" {
		t.Fatal("archive reachable before password change")
	}
	newPW := "a brand new passphrase"
	if r := d.post("/password", "/password", url.Values{"current": {testPassword}, "new": {newPW}, "confirm": {newPW}}); r.path != "/profile" {
		t.Fatalf("password change: %s", r.path)
	}

	// Promote dave to admin; now root can be demoted, dave must enroll 2FA.
	if r := c.post(fmt.Sprintf("/admin/users/%d", dave.ID), fmt.Sprintf("/admin/users/%d", dave.ID), url.Values{"role": {"admin"}}); r.code != 200 {
		t.Fatalf("promote: %d", r.code)
	}
	if r := d.get("/"); r.path != "/setup/2fa" {
		t.Fatalf("new admin not forced to enroll: %s", r.path)
	}
	// Disabling dave ends dave's sessions.
	if r := c.post(fmt.Sprintf("/admin/users/%d", dave.ID), fmt.Sprintf("/admin/users/%d/disable", dave.ID), nil); r.code != 200 {
		t.Fatal(r.code)
	}
	if r := d.get("/setup/2fa"); r.path != "/login" {
		t.Fatal("disabled user still logged in")
	}
	// dave is disabled, so root is again the last *active* admin.
	if err := e.st.SetUserDisabled(context.Background(), "test", adminID, true); err == nil {
		t.Fatal("last active admin disabled")
	}
	if r := c.post(fmt.Sprintf("/admin/users/%d", dave.ID), fmt.Sprintf("/admin/users/%d/delete", dave.ID), nil); r.path != "/admin/users" {
		t.Fatalf("delete: %s", r.path)
	}
	for _, a := range []string{"user.create", "user.update", "user.disable", "user.delete", "user.password_change"} {
		if auditCount(t, e.st, a) == 0 {
			t.Errorf("%s not audited", a)
		}
	}

	// Require 2FA for all users: a plain user without TOTP must enroll.
	if r := c.post("/admin/settings", "/admin/settings", url.Values{"require_2fa": {"1"}}); r.code != 200 {
		t.Fatal(r.code)
	}
	e.createUser("frank", store.RoleUser, false)
	f := e.client()
	if r := f.login("frank"); r.path != "/setup/2fa" {
		t.Fatalf("require_2fa_all ignored: %s", r.path)
	}
}

func TestCSRFRejection(t *testing.T) {
	e := newEnv(t)
	e.createUser("gina", store.RoleUser, false)
	c := e.client()
	c.login("gina")
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}}, nil); r.code != 403 {
		t.Fatalf("missing token: %d", r.code)
	}
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}, "csrf_token": {"forged"}}, nil); r.code != 403 {
		t.Fatalf("forged token: %d", r.code)
	}
	m := csrfRE.FindStringSubmatch(c.get("/profile").body)
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}, "csrf_token": {m[1]}},
		map[string]string{"Origin": "https://evil.example"}); r.code != 403 {
		t.Fatalf("cross-origin: %d", r.code)
	}
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}, "csrf_token": {m[1]}},
		map[string]string{"Sec-Fetch-Site": "cross-site"}); r.code != 403 {
		t.Fatalf("cross-site: %d", r.code)
	}
	// Another session's token does not work.
	c2 := e.client()
	c2.login("gina")
	m2 := csrfRE.FindStringSubmatch(c2.get("/profile").body)
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}, "csrf_token": {m2[1]}}, nil); r.code != 403 {
		t.Fatalf("token of another session: %d", r.code)
	}
	// htmx header variant works.
	if r := c.do(http.MethodPost, "/profile/language", url.Values{"language": {"de"}},
		map[string]string{"X-CSRF-Token": m[1], "HX-Request": "true"}); r.code != 200 || r.hdr.Get("HX-Redirect") == "" {
		t.Fatalf("htmx token: %d", r.code)
	}
	if u, _ := e.st.GetUserByUsername(context.Background(), "gina"); u.Language != "de" {
		t.Fatal("language not saved")
	}
	// GET never changes state.
	if r := c.get("/logout"); r.code == 200 && r.path == "/login" {
		t.Fatal("GET /logout logged out")
	}
}

func TestLockoutAndThrottle(t *testing.T) {
	e := newEnv(t)
	e.createUser("hank", store.RoleUser, false)
	// Throttle: 5 free failures per IP/username, then exponential backoff.
	c := e.client()
	for i := range 6 {
		if r := c.do(http.MethodPost, "/login", url.Values{"username": {"nobody"}, "password": {"x"}}, nil); r.code != 401 {
			t.Fatalf("attempt %d: %d", i, r.code)
		}
	}
	if r := c.do(http.MethodPost, "/login", url.Values{"username": {"nobody"}, "password": {"x"}}, nil); r.code != 429 {
		t.Fatalf("throttle: %d", r.code)
	}

	// The state lives in the database: a second instance (replica) on the
	// same database sees the same block, per IP and per user.
	srv2, err := New(Options{Logger: e.srv.opts.Logger, Store: e.st, Box: e.box, Syncer: stubSyncer{}, InstanceName: "Replica"})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(srv2.Handler())
	defer ts2.Close()
	login2 := func(user string) int {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, ts2.URL+"/login",
			strings.NewReader(url.Values{"username": {user}, "password": {"x"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	if code := login2("someone-else"); code != 429 {
		t.Fatalf("replica: IP not blocked: %d", code)
	}
	if err := e.st.ThrottleReset(context.Background(), "ip:127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if code := login2("nobody"); code != 429 {
		t.Fatalf("replica: user not blocked: %d", code)
	}
	if code := login2("someone-else"); code != 401 {
		t.Fatalf("replica: unrelated user blocked: %d", code)
	}

	// Database lockout after 10 failures (in-memory throttle relaxed to reach it).
	e.srv.throttle.Free = 1000
	for range lockoutFailures {
		c.do(http.MethodPost, "/login", url.Values{"username": {"hank"}, "password": {"wrong wrong wrong"}}, nil)
	}
	if r := c.login("hank"); r.code != 401 {
		t.Fatalf("locked account logged in: %d", r.code)
	}
	if u, _ := e.st.GetUserByUsername(context.Background(), "hank"); u.LockedUntil == nil || !u.LockedUntil.After(time.Now()) {
		t.Fatal("no lockout recorded")
	}
	// Enabling (CLI/admin recovery) clears the lockout.
	u, _ := e.st.GetUserByUsername(context.Background(), "hank")
	if err := e.st.SetUserDisabled(context.Background(), "test", u.ID, false); err != nil {
		t.Fatal(err)
	}
	if r := c.login("hank"); r.path != "/" {
		t.Fatalf("after unlock: %s", r.path)
	}
}

func TestSessionLifecycle(t *testing.T) {
	e := newEnv(t)
	id, _ := e.createUser("ivy", store.RoleUser, false)
	a, b := e.client(), e.client()
	a.login("ivy")
	b.login("ivy")
	if r := a.get("/profile"); strings.Count(r.body, "/profile/sessions/revoke") != 1 {
		t.Fatal("other session not listed")
	}
	// Idle timeout: make b's session look idle.
	_, _ = e.st.Pool.Exec(context.Background(), `UPDATE sessions SET last_seen_at = now() - interval '3 hours' WHERE user_id=$1 AND id = $2`,
		id, sessionID(b.cookie()))
	if r := b.get("/"); r.path != "/login" {
		t.Fatal("idle session still valid")
	}
	b.login("ivy")
	// Absolute timeout.
	_, _ = e.st.Pool.Exec(context.Background(), `UPDATE sessions SET expires_at = now() - interval '1 second' WHERE id = $1`, sessionID(b.cookie()))
	if r := b.get("/"); r.path != "/login" {
		t.Fatal("expired session still valid")
	}
	b.login("ivy")
	// Password change revokes the other session and rotates the own one.
	before := a.cookie()
	pw := "another long passphrase"
	a.post("/password", "/password", url.Values{"current": {testPassword}, "new": {pw}, "confirm": {pw}})
	if a.cookie() == before {
		t.Fatal("session not rotated on password change")
	}
	if r := a.get("/"); r.path != "/" {
		t.Fatal("own session lost")
	}
	if r := b.get("/"); r.path != "/login" {
		t.Fatal("other session survived password change")
	}
	if n, err := e.st.DeleteExpiredSessions(context.Background(), 2*time.Hour); err != nil || n != 0 {
		t.Fatalf("cleanup: %d %v", n, err)
	}
}

func TestAdminAccountFlow(t *testing.T) {
	e := newEnv(t)
	_, secret := e.createUser("root", store.RoleAdmin, true)
	c := e.client()
	c.loginTOTP("root", secret)

	r := c.post("/admin/servers/new", "/admin/servers/new", url.Values{"name": {"mail"}, "kind": {"stalwart"}, "base_url": {"https://user:pw@x"}})
	if r.code != 422 {
		t.Fatalf("URL with credentials accepted: %d", r.code)
	}
	r = c.post("/admin/servers/new", "/admin/servers/new", url.Values{"name": {"mail"}, "kind": {"stalwart"}, "base_url": {"https://mail.example/"}})
	if !strings.HasPrefix(r.path, "/admin/servers/") || !strings.Contains(r.body, "Server created") {
		t.Fatalf("server create: %s %d", r.path, r.code)
	}
	srvs, _ := e.st.ListServers(context.Background())
	r = c.post("/admin/accounts/new", "/admin/accounts/new", url.Values{"server_id": {fmt.Sprint(srvs[0].ID)}, "email": {"x@example.com"},
		"auth_mode": {"app_password"}, "secret": {"app-secret-value"}, "interval": {"30m"}})
	if !strings.HasPrefix(r.path, "/admin/accounts/") || strings.Contains(r.body, "app-secret-value") {
		t.Fatalf("account create: %s", r.path)
	}
	accs, _ := e.st.ListAccounts(context.Background())
	acc := fmt.Sprintf("/admin/accounts/%d", accs[0].ID)
	if accs[0].SyncInterval != 30*time.Minute {
		t.Fatal("interval not saved")
	}
	// Server with accounts cannot be deleted.
	srv := fmt.Sprintf("/admin/servers/%d", srvs[0].ID)
	if r := c.post(srv, srv+"/delete", nil); r.path != srv {
		t.Fatal("server with accounts deleted")
	}
	// Sync now: queued, then "already running" (htmx fragment).
	if r := c.post(acc, acc+"/sync", nil); !strings.Contains(r.body, "Sync queued") {
		t.Fatal("sync not queued")
	}
	m := csrfRE.FindStringSubmatch(c.get(acc).body)
	r = c.do(http.MethodPost, acc+"/sync", url.Values{"csrf_token": {m[1]}}, map[string]string{"HX-Request": "true"})
	if !strings.Contains(r.body, `id="sync-status"`) || !strings.Contains(r.body, "already running") || strings.Contains(r.body, "<html") {
		t.Fatalf("htmx sync fragment: %s", r.body)
	}
	if r := c.get(acc + "/status"); !strings.Contains(r.body, `hx-trigger="every 3s"`) {
		t.Fatal("status fragment does not poll while queued")
	}
	if auditCount(t, e.st, "sync.trigger") != 1 {
		t.Fatal("sync trigger not audited")
	}
	// Test connection renders the error (stub has no DAV) without leaking the secret.
	if r := c.post(acc, acc+"/test", nil); !strings.Contains(r.body, "Connection failed") || strings.Contains(r.body, "app-secret-value") {
		t.Fatal("test connection result missing")
	}
	// Replace secret, disable, assign a user.
	c.post(acc, acc+"/secret", url.Values{"secret": {"new-secret"}})
	got, _ := e.st.GetAccount(context.Background(), accs[0].ID)
	if sec, _ := got.Secret(e.box); sec != "new-secret" {
		t.Fatal("secret not replaced")
	}
	c.post(acc, acc+"/disable", nil)
	if got, _ := e.st.GetAccount(context.Background(), accs[0].ID); got.Enabled {
		t.Fatal("not disabled")
	}
	uid, _ := e.createUser("jo", store.RoleUser, false)
	c.post(acc, acc+"/access", url.Values{"user_id": {fmt.Sprint(uid)}})
	if ids, _ := e.st.UserAccountIDs(context.Background(), uid); len(ids) != 1 {
		t.Fatal("assignment not saved")
	}
	for _, a := range []string{"server.create", "account.create", "account.secret_replace", "account.disable", "account.access_set"} {
		if auditCount(t, e.st, a) == 0 {
			t.Errorf("%s not audited", a)
		}
	}
	// Rendered pages never contain stored secrets.
	for _, p := range []string{acc, "/admin/accounts", "/"} {
		if r := c.get(p); strings.Contains(r.body, "new-secret") {
			t.Fatalf("%s leaks the secret", p)
		}
	}
}
