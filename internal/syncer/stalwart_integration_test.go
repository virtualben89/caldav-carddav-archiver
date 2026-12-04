// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package syncer_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

// stalwart talks to a real Stalwart server (ARCHIVER_TEST_STALWART_URL) as
// the bootstrap admin (ARCHIVER_TEST_STALWART_ADMIN = "user:password").
type stalwart struct {
	t          *testing.T
	base       string
	user, pass string
	hc         *http.Client
}

func newStalwart(t *testing.T) *stalwart {
	base := os.Getenv("ARCHIVER_TEST_STALWART_URL")
	admin := os.Getenv("ARCHIVER_TEST_STALWART_ADMIN")
	if base == "" || admin == "" {
		t.Skip("ARCHIVER_TEST_STALWART_URL / ARCHIVER_TEST_STALWART_ADMIN not set")
	}
	user, pass, _ := strings.Cut(admin, ":")
	return &stalwart{t: t, base: strings.TrimRight(base, "/"), user: user, pass: pass, hc: &http.Client{Timeout: 30 * time.Second}}
}

func (s *stalwart) do(method, path, user, pass, ctype, body string) (int, []byte) {
	s.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, s.base+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.SetBasicAuth(user, pass)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if method == "PROPFIND" {
		req.Header.Set("Depth", "1")
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// jmap runs management calls as the admin and fails on any notCreated.
func (s *stalwart) jmap(calls string) {
	s.t.Helper()
	code, b := s.do(http.MethodGet, "/jmap/session", s.user, s.pass, "", "")
	if code != 200 {
		s.t.Fatalf("jmap session: %d %s", code, b)
	}
	var sess struct {
		PrimaryAccounts map[string]string `json:"primaryAccounts"`
	}
	if err := json.Unmarshal(b, &sess); err != nil {
		s.t.Fatal(err)
	}
	acct := sess.PrimaryAccounts["urn:stalwart:jmap"]
	calls = strings.ReplaceAll(calls, "$ACCOUNT", acct)
	code, b = s.do(http.MethodPost, "/jmap", s.user, s.pass, "application/json",
		`{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":`+calls+`}`)
	if code != 200 || bytes.Contains(b, []byte("notCreated")) || bytes.Contains(b, []byte(`"error"`)) {
		s.t.Fatalf("jmap: %d %s", code, b)
	}
}

func (s *stalwart) put(user, pass, path, ctype, body string) {
	s.t.Helper()
	if code, b := s.do(http.MethodPut, path, user, pass, ctype, body); code != 201 && code != 204 {
		s.t.Fatalf("PUT %s: %d %s", path, code, b)
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func TestStalwart(t *testing.T) {
	sw := newStalwart(t)
	pool := dbtest.Pool(t)
	ctx := context.Background()

	// Fresh domain + user + service account (impersonate) per run.
	suffix := randHex(4)
	domain := "t" + suffix + ".test"
	alice, alicePW := "alice@"+domain, "Alice-Lantern-"+randHex(8)
	svc, svcPW := "archiver@"+domain, "Svc-Kangaroo-"+randHex(8)
	sw.jmap(`[["x:Domain/set",{"accountId":"$ACCOUNT","create":{"d":{"name":"` + domain + `","enable":true}}},"c0"],
		["x:Account/set",{"accountId":"$ACCOUNT","create":{
		 "a":{"@type":"User","name":"alice","domainId":"#d","credentials":{"0":{"@type":"Password","secret":"` + alicePW + `"}}},
		 "s":{"@type":"User","name":"archiver","domainId":"#d","credentials":{"0":{"@type":"Password","secret":"` + svcPW + `"}},
		      "permissions":{"@type":"Merge","enabledPermissions":{"impersonate":true}}}}},"c1"]]`)

	calHome := "/dav/cal/" + url.PathEscape(alice) + "/"
	cardHome := "/dav/card/" + url.PathEscape(alice) + "/"
	// First access creates the default calendar and address book.
	sw.do("PROPFIND", calHome, alice, alicePW, "", "")
	sw.do("PROPFIND", cardHome, alice, alicePW, "", "")
	sw.put(alice, alicePW, calHome+"default/e1.ics", "text/calendar", event("e1-"+suffix, "Kickoff"))
	sw.put(alice, alicePW, calHome+"default/e2.ics", "text/calendar", event("e2-"+suffix, "Retro"))
	sw.put(alice, alicePW, calHome+"default/t1.ics", "text/calendar", todo("t1-"+suffix, "File taxes"))
	sw.put(alice, alicePW, cardHome+"default/c1.vcf", "text/vcard", card("c1-"+suffix, "Zoë Example"))
	sw.put(alice, alicePW, cardHome+"default/c2.vcf", "text/vcard", card("c2-"+suffix, "Max Mustermann"))

	box, _ := secrets.New(bytes.Repeat([]byte{3}, 32))
	st := &store.Store{Pool: pool}
	sy := syncer.New(st, box, syncer.Options{Logger: slog.New(slog.DiscardHandler)})
	srvID, err := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "stalwart", BaseURL: sw.base})
	if err != nil {
		t.Fatal(err)
	}
	accID, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srvID, Email: alice, AuthMode: "app_password", Username: alice}, alicePW)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, pool: pool, st: st, box: box, sy: sy, acc: accID}

	sum := e.sync("success")
	e.counts(sum, 5, 0, 0, 0)
	if sum.CollectionsSeen < 2 {
		t.Fatalf("collections %d", sum.CollectionsSeen)
	}
	if n := e.scalar(`SELECT count(*) FROM items i JOIN item_versions v ON v.id=i.current_version_id
		WHERE (i.kind='event' AND v.summary='Kickoff') OR (i.kind='todo' AND v.summary='File taxes') OR (i.kind='contact' AND v.fn='Zoë Example')`); n != 3 {
		t.Fatalf("extracted fields: %d rows", n)
	}

	// Modify -> version 2.
	sw.put(alice, alicePW, calHome+"default/e1.ics", "text/calendar", event("e1-"+suffix, "Kickoff (moved)"))
	e.counts(e.sync("success"), 0, 1, 0, 0)
	if n := e.scalar(`SELECT max(v.version_no) FROM item_versions v JOIN items i ON i.id=v.item_id WHERE i.uid=$1`, "e1-"+suffix); n != 2 {
		t.Fatalf("version_no %d", n)
	}

	// Delete -> deleted_at set, versions kept.
	if code, _ := sw.do(http.MethodDelete, cardHome+"default/c2.vcf", alice, alicePW, "", ""); code != 204 {
		t.Fatalf("DELETE: %d", code)
	}
	e.counts(e.sync("success"), 0, 0, 1, 0)
	if n := e.scalar(`SELECT count(*) FROM items i JOIN item_versions v ON v.item_id=i.id WHERE i.uid=$1 AND i.deleted_at IS NOT NULL`, "c2-"+suffix); n != 1 {
		t.Fatal("c2 not marked deleted with its version kept")
	}

	// Unchanged -> no new versions.
	before := e.scalar(`SELECT count(*) FROM item_versions`)
	e.counts(e.sync("success"), 0, 0, 0, 0)
	if after := e.scalar(`SELECT count(*) FROM item_versions`); after != before {
		t.Fatalf("versions %d -> %d on unchanged sync", before, after)
	}

	// Service account: master-user login "user%svc" sees alice's data.
	srv2, err := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "stalwart-svc", BaseURL: sw.base})
	if err != nil {
		t.Fatal(err)
	}
	acc2, err := st.CreateAccount(ctx, "test", box, store.Account{
		ServerID: srv2, Email: alice, AuthMode: "service_account", Username: alice + "%" + svc,
	}, svcPW)
	if err != nil {
		t.Fatal(err)
	}
	e.acc = acc2
	e.counts(e.sync("success"), 4, 0, 0, 0)
}
