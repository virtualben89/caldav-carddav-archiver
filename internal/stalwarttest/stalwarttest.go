// SPDX-License-Identifier: AGPL-3.0-only

// Package stalwarttest provisions throwaway domains, accounts and API keys
// on the Stalwart test server (ARCHIVER_TEST_STALWART_URL, admin
// ARCHIVER_TEST_STALWART_ADMIN = "user:password") through its JMAP
// management API, and removes them when the test ends. Test helper only.
package stalwarttest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Admin talks to the Stalwart test server.
type Admin struct {
	t          *testing.T
	URL        string
	user, pass string
	hc         *http.Client
}

// New returns the admin client or skips the test if not configured.
func New(t *testing.T) *Admin {
	t.Helper()
	base, admin := os.Getenv("ARCHIVER_TEST_STALWART_URL"), os.Getenv("ARCHIVER_TEST_STALWART_ADMIN")
	if base == "" || admin == "" {
		t.Skip("ARCHIVER_TEST_STALWART_URL / ARCHIVER_TEST_STALWART_ADMIN not set")
	}
	user, pass, _ := strings.Cut(admin, ":")
	return &Admin{t: t, URL: strings.TrimRight(base, "/"), user: user, pass: pass, hc: &http.Client{Timeout: 60 * time.Second}}
}

// Rand returns n random bytes as hex.
func Rand(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Do sends one request with basic auth and returns status and body.
func (a *Admin) Do(method, path, user, pass, ctype, body string) (int, []byte) {
	a.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, a.URL+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	req.SetBasicAuth(user, pass)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if method == "PROPFIND" {
		req.Header.Set("Depth", "1")
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// JMAP runs method calls as user (default: the admin) in the caller's
// management account ("$ACCOUNT" is substituted) and returns the method
// responses' arguments. Any error or notCreated/notDestroyed fails the test
// unless lenient.
func (a *Admin) JMAP(user, pass string, lenient bool, calls ...[]any) []map[string]json.RawMessage {
	a.t.Helper()
	if user == "" {
		user, pass = a.user, a.pass
	}
	code, b := a.Do(http.MethodGet, "/jmap/session", user, pass, "", "")
	if code != 200 {
		a.t.Fatalf("jmap session %s: %d %s", user, code, b)
	}
	var sess struct {
		Primary map[string]string `json:"primaryAccounts"`
	}
	_ = json.Unmarshal(b, &sess)
	body, _ := json.Marshal(map[string]any{"using": []string{"urn:ietf:params:jmap:core", "urn:stalwart:jmap"}, "methodCalls": calls})
	body = bytes.ReplaceAll(body, []byte(`"$ACCOUNT"`), []byte(`"`+sess.Primary["urn:stalwart:jmap"]+`"`))
	code, b = a.Do(http.MethodPost, "/jmap", user, pass, "application/json", string(body))
	var resp struct {
		MethodResponses [][3]json.RawMessage `json:"methodResponses"`
	}
	if code != 200 || json.Unmarshal(b, &resp) != nil {
		a.t.Fatalf("jmap: %d %s", code, b)
	}
	if !lenient && (bytes.Contains(b, []byte("notCreated")) || bytes.Contains(b, []byte("notDestroyed")) ||
		bytes.Contains(b, []byte(`["error"`)) || bytes.Contains(b, []byte("notUpdated"))) {
		a.t.Fatalf("jmap: %s", b)
	}
	out := make([]map[string]json.RawMessage, len(resp.MethodResponses))
	for i, mr := range resp.MethodResponses {
		_ = json.Unmarshal(mr[1], &out[i])
	}
	return out
}

// Domain is a throwaway domain.
type Domain struct {
	Name string
	ID   string
}

// NewDomain creates a random domain and destroys it (with all its
// accounts and auto-created DKIM signatures) when the test ends.
func (a *Admin) NewDomain() Domain {
	a.t.Helper()
	d := Domain{Name: "m4" + Rand(4) + ".test"}
	res := a.JMAP("", "", false, []any{"x:Domain/set", map[string]any{"accountId": "$ACCOUNT", "create": map[string]any{"d": map[string]any{"name": d.Name, "enable": true}}}, "c"})
	var created map[string]struct{ ID string }
	_ = json.Unmarshal(res[0]["created"], &created)
	d.ID = created["d"].ID
	a.t.Cleanup(func() { a.removeDomain(d) })
	return d
}

func (a *Admin) removeDomain(d Domain) {
	res := a.JMAP("", "", true, []any{"x:Account/query", map[string]any{"accountId": "$ACCOUNT", "filter": map[string]any{"domainId": d.ID}, "limit": 5000}, "q"})
	var ids []string
	_ = json.Unmarshal(res[0]["ids"], &ids)
	for len(ids) > 0 {
		n := min(len(ids), 400)
		a.JMAP("", "", true, []any{"x:Account/set", map[string]any{"accountId": "$ACCOUNT", "destroy": ids[:n]}, "x"})
		ids = ids[n:]
	}
	for range 3 {
		res = a.JMAP("", "", true, []any{"x:Domain/set", map[string]any{"accountId": "$ACCOUNT", "destroy": []string{d.ID}}, "d"})
		var nd map[string]struct {
			Linked []struct {
				Object string `json:"object"`
				ID     string `json:"id"`
			} `json:"linkedObjects"`
		}
		if json.Unmarshal(res[0]["notDestroyed"], &nd) != nil || len(nd) == 0 {
			return
		}
		for _, x := range nd[d.ID].Linked {
			a.JMAP("", "", true, []any{"x:" + x.Object + "/set", map[string]any{"accountId": "$ACCOUNT", "destroy": []string{x.ID}}, "l"})
		}
	}
	a.t.Logf("stalwarttest: domain %s could not be removed", d.Name)
}

// User describes an account to create.
type User struct {
	Name        string
	Password    string
	Permissions map[string]any // e.g. {"@type":"Replace","enabledPermissions":{...}}; nil = inherit
}

// CreateUsers creates accounts in d (in batches) and returns their ids by name.
func (a *Admin) CreateUsers(d Domain, users ...User) map[string]string {
	a.t.Helper()
	ids := map[string]string{}
	for len(users) > 0 {
		n := min(len(users), 100)
		create := map[string]any{}
		for _, u := range users[:n] {
			acc := map[string]any{"@type": "User", "name": u.Name, "domainId": d.ID,
				"credentials": map[string]any{"0": map[string]any{"@type": "Password", "secret": u.Password}}}
			if u.Permissions != nil {
				acc["roles"] = map[string]any{"@type": "Custom", "roleIds": map[string]any{}}
				acc["permissions"] = u.Permissions
			}
			create[u.Name] = acc
		}
		res := a.JMAP("", "", false, []any{"x:Account/set", map[string]any{"accountId": "$ACCOUNT", "create": create}, "c"})
		var created map[string]struct{ ID string }
		_ = json.Unmarshal(res[0]["created"], &created)
		for k, v := range created {
			ids[k] = v.ID
		}
		users = users[n:]
	}
	return ids
}

// Replace returns a permission set granting exactly perms.
func Replace(perms ...string) map[string]any {
	m := map[string]any{}
	for _, p := range perms {
		m[p] = true
	}
	return map[string]any{"@type": "Replace", "enabledPermissions": m}
}

// APIKey creates an API key owned by user (who needs sysApiKeyCreate),
// restricted to perms. The key is destroyed with the user.
func (a *Admin) APIKey(user, pass string, perms ...string) string {
	a.t.Helper()
	m := map[string]bool{}
	for _, p := range perms {
		m[p] = true
	}
	res := a.JMAP(user, pass, false, []any{"x:ApiKey/set", map[string]any{"accountId": "$ACCOUNT", "create": map[string]any{
		"k": map[string]any{"description": "archiver test", "permissions": map[string]any{"@type": "Replace", "permissions": m}}}}, "k"})
	var created map[string]struct{ Secret string }
	_ = json.Unmarshal(res[0]["created"], &created)
	if created["k"].Secret == "" {
		a.t.Fatal("no API key secret returned")
	}
	return created["k"].Secret
}

// Put stores a DAV resource as user.
func (a *Admin) Put(user, pass, path, ctype, body string) {
	a.t.Helper()
	if code, b := a.Do(http.MethodPut, path, user, pass, ctype, body); code != 201 && code != 204 {
		a.t.Fatalf("PUT %s: %d %s", path, code, b)
	}
}

// Event returns a minimal VEVENT calendar object.
func Event(uid, summary string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20261201T100000Z\r\nDTSTART:20261210T100000Z\r\nDTEND:20261210T110000Z\r\nSUMMARY:" + summary +
		"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}
