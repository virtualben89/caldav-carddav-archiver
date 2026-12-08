// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// routeClass is the expected access level of every registered route. A route
// added to routeTable without an entry here fails TestRouteMatrix, so every
// new route is classified (and therefore checked) explicitly.
var routeClass = map[string]level{
	"GET /healthz": lvPublic, "GET /readyz": lvPublic, "GET /static/": lvPublic, "/": lvPublic,
	"GET /login": lvPublic, "POST /login": lvPublic, "POST /logout": lvPublic,

	"GET /login/2fa": lvPending, "POST /login/2fa": lvPending,
	"GET /setup/2fa": lvSetup, "POST /setup/2fa": lvSetup, "GET /password": lvSetup, "POST /password": lvSetup,

	"GET /{$}": lvUser, "GET /archive": lvUser, "GET /archive/accounts/{id}": lvUser, "GET /archive/collections/{id}": lvUser,
	"GET /archive/items/{id}": lvUser, "GET /archive/versions/{id}/download": lvUser, "GET /search": lvUser,
	"GET /search/collections": lvUser, "GET /export": lvUser, "POST /export": lvUser,
	"GET /profile": lvUser, "POST /profile/language": lvUser, "POST /profile/2fa/disable": lvUser,
	"POST /profile/recovery-codes": lvUser, "POST /profile/sessions/revoke": lvUser,

	"GET /admin/servers": lvAdmin, "GET /admin/servers/new": lvAdmin, "POST /admin/servers/new": lvAdmin,
	"GET /admin/servers/{id}": lvAdmin, "POST /admin/servers/{id}": lvAdmin, "POST /admin/servers/{id}/delete": lvAdmin,
	"POST /admin/servers/{id}/api-key": lvAdmin, "POST /admin/servers/{id}/service-account": lvAdmin,
	"POST /admin/servers/{id}/test-api": lvAdmin, "POST /admin/servers/{id}/discover": lvAdmin, "POST /admin/servers/{id}/removed": lvAdmin,
	"GET /admin/import": lvAdmin, "POST /admin/import": lvAdmin, "GET /admin/import/{id}/accounts": lvAdmin,
	"POST /admin/import/{id}/accounts": lvAdmin, "GET /admin/import/{id}/auth": lvAdmin, "POST /admin/import/{id}/auth": lvAdmin,
	"GET /admin/import/{id}/done": lvAdmin, "POST /admin/import/{id}/sync": lvAdmin, "POST /admin/import/{id}/retest": lvAdmin,
	"GET /admin/accounts": lvAdmin, "GET /admin/accounts/new": lvAdmin, "POST /admin/accounts/new": lvAdmin,
	"GET /admin/accounts/{id}": lvAdmin, "POST /admin/accounts/{id}": lvAdmin, "POST /admin/accounts/{id}/secret": lvAdmin,
	"POST /admin/accounts/{id}/enable": lvAdmin, "POST /admin/accounts/{id}/disable": lvAdmin, "POST /admin/accounts/{id}/test": lvAdmin,
	"POST /admin/accounts/{id}/sync": lvAdmin, "GET /admin/accounts/{id}/status": lvAdmin, "POST /admin/accounts/{id}/access": lvAdmin,
	"POST /admin/accounts/retest": lvAdmin, "POST /admin/accounts/{id}/auth": lvAdmin, "POST /admin/accounts/{id}/retention": lvAdmin,
	"POST /admin/accounts/{id}/retention/run": lvAdmin, "POST /admin/accounts/{id}/purge": lvAdmin,
	"POST /admin/accounts/{id}/restore-credential": lvAdmin, "POST /admin/accounts/{id}/restore-test": lvAdmin,
	"GET /admin/users": lvAdmin, "GET /admin/users/new": lvAdmin, "POST /admin/users/new": lvAdmin, "GET /admin/users/{id}": lvAdmin,
	"POST /admin/users/{id}": lvAdmin, "POST /admin/users/{id}/password": lvAdmin, "POST /admin/users/{id}/disable": lvAdmin,
	"POST /admin/users/{id}/enable": lvAdmin, "POST /admin/users/{id}/reset-2fa": lvAdmin, "POST /admin/users/{id}/delete": lvAdmin,
	"POST /admin/users/{id}/access": lvAdmin,
	"GET /admin/settings":           lvAdmin, "POST /admin/settings": lvAdmin,
	"GET /admin/guards": lvAdmin, "POST /admin/guards/{id}/apply": lvAdmin, "POST /admin/guards/{id}/keep": lvAdmin,
	"GET /admin/notifications": lvAdmin, "POST /admin/notifications/settings": lvAdmin, "GET /admin/notifications/new": lvAdmin,
	"POST /admin/notifications/new": lvAdmin, "GET /admin/notifications/{id}": lvAdmin, "POST /admin/notifications/{id}": lvAdmin,
	"POST /admin/notifications/{id}/delete": lvAdmin, "POST /admin/notifications/{id}/test": lvAdmin,
	"GET /admin/restore": lvAdmin, "GET /admin/restore/new": lvAdmin, "POST /admin/restore/preview": lvAdmin,
	"POST /admin/restore/start": lvAdmin, "GET /admin/restore/{id}": lvAdmin, "GET /admin/restore/{id}/progress": lvAdmin,
	"POST /admin/restore/{id}/cancel": lvAdmin,
	"GET /admin/audit":                lvAdmin, "GET /admin/audit.csv": lvAdmin,
}

// concrete turns a pattern into a request: method (GET for method-less
// patterns) and a path with {id} = 1.
func concrete(pattern string) (string, string) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		method, path = http.MethodGet, pattern
	}
	path = strings.ReplaceAll(strings.ReplaceAll(path, "{id}", "1"), "{$}", "")
	return method, path
}

// TestRouteMatrix enumerates every registered route and checks the
// classification, anonymous access, non-admin access to admin routes and the
// CSRF requirement of every state-changing route.
func TestRouteMatrix(t *testing.T) {
	e := newEnv(t)
	static, _ := fs.Sub(staticFS, "static")
	table := e.srv.routeTable(static)

	seen := map[string]bool{}
	for _, rt := range table {
		seen[rt.pattern] = true
		want, ok := routeClass[rt.pattern]
		switch {
		case !ok:
			t.Errorf("route %q is not classified in routeClass", rt.pattern)
		case want != rt.lv:
			t.Errorf("route %q: level %d, classified as %d", rt.pattern, rt.lv, want)
		case rt.lv == lvPublic && rt.raw == nil, rt.lv != lvPublic && rt.h == nil:
			t.Errorf("route %q: handler missing for its level", rt.pattern)
		}
	}
	for p := range routeClass {
		if !seen[p] {
			t.Errorf("classified route %q is not registered", p)
		}
	}

	e.createUser("admin", store.RoleAdmin, false) // never logs in; owns nothing
	e.createUser("bob", store.RoleUser, false)
	anon, bob := e.client(), e.client()
	if r := bob.login("bob"); r.path != "/" {
		t.Fatalf("bob login: %s", r.path)
	}
	m := csrfRE.FindStringSubmatch(bob.get("/profile").body)
	if m == nil {
		t.Fatal("no CSRF token")
	}
	tok := m[1]

	for _, rt := range table {
		method, path := concrete(rt.pattern)
		state := method != http.MethodGet && method != http.MethodHead
		// Public GETs need nothing; POST /login is the only state change
		// without a session (origin check only, covered elsewhere).
		if rt.lv == lvPublic && (!state || path == "/login") {
			continue
		}

		// Anonymous: GET ends at the login page; POST is refused (403 by the
		// CSRF layer, no session) and never reaches the handler.
		r := anon.do(method, path, url.Values{"x": {"1"}}, nil)
		if state && r.code != http.StatusForbidden {
			t.Errorf("anonymous %s: %d", rt.pattern, r.code)
		}
		if !state && (r.path != "/login" || r.code != http.StatusOK) {
			t.Errorf("anonymous %s: ended at %s (%d)", rt.pattern, r.path, r.code)
		}

		// Every state change needs the token: without it (and with a wrong
		// one) a logged-in user gets 403 regardless of the route's level.
		if state {
			for _, form := range []url.Values{{"x": {"1"}}, {"csrf_token": {"wrong"}}} {
				if r := bob.do(method, path, form, nil); r.code != http.StatusForbidden {
					t.Errorf("no/invalid CSRF %s: %d", rt.pattern, r.code)
				}
			}
			if r := bob.do(method, path, nil, map[string]string{"X-CSRF-Token": "wrong"}); r.code != http.StatusForbidden {
				t.Errorf("invalid CSRF header %s: %d", rt.pattern, r.code)
			}
			// A valid token from a cross-site request is refused too.
			for k, v := range map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"} {
				if r := bob.do(method, path, url.Values{"csrf_token": {tok}}, map[string]string{k: v}); r.code != http.StatusForbidden {
					t.Errorf("cross-site %s (%s): %d", rt.pattern, k, r.code)
				}
			}
		}

		// A non-admin with a valid token gets 403 on every admin route.
		if rt.lv == lvAdmin {
			var r resp
			if state {
				r = bob.post("/profile", path, url.Values{})
			} else {
				r = bob.get(path)
			}
			if r.code != http.StatusForbidden {
				t.Errorf("non-admin %s: %d (%s)", rt.pattern, r.code, r.path)
			}
		}
	}
}
