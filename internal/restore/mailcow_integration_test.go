// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration && mailcow

package restore_test

// Opt-in checks against a real mailcow-dockerized instance (never in CI):
// provider listing, DAV discovery, sync (incl. sync-token invalidation and
// the deletion guard) and restore on SOGo. Run with `make test-mailcow`.
//
//	ARCHIVER_TEST_MAILCOW_URL       e.g. https://127.0.0.1:18443
//	ARCHIVER_TEST_MAILCOW_API_KEY   read-only API key
//	ARCHIVER_TEST_MAILCOW_API_KEY_RW optional: temporary mailbox lifecycle
//	ARCHIVER_TEST_MAILCOW_ALICE / _BOB  "email:app-password" (DAV app passwords)
//	ARCHIVER_TEST_MAILCOW_INSECURE=1 skip TLS verification (mailcow's
//	  generated self-signed cert has no SAN, which Go refuses even when trusted)

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/jobs"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/stalwarttest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

type mcUser struct{ email, pw string }

type mailcowEnv struct {
	t        *testing.T
	base     string
	key, rw  string
	insecure bool
	hc       *http.Client
}

func newMailcow(t *testing.T) (*mailcowEnv, mcUser, mcUser) {
	t.Helper()
	m := &mailcowEnv{t: t, base: strings.TrimRight(os.Getenv("ARCHIVER_TEST_MAILCOW_URL"), "/"),
		key: os.Getenv("ARCHIVER_TEST_MAILCOW_API_KEY"), rw: os.Getenv("ARCHIVER_TEST_MAILCOW_API_KEY_RW"),
		insecure: os.Getenv("ARCHIVER_TEST_MAILCOW_INSECURE") == "1"}
	user := func(env string) mcUser {
		e, p, _ := strings.Cut(os.Getenv(env), ":")
		return mcUser{e, p}
	}
	alice, bob := user("ARCHIVER_TEST_MAILCOW_ALICE"), user("ARCHIVER_TEST_MAILCOW_BOB")
	if m.base == "" || m.key == "" || alice.pw == "" || bob.pw == "" {
		t.Skip("ARCHIVER_TEST_MAILCOW_* not set")
	}
	m.hc = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: m.insecure}}} //nolint:gosec // opt-in for the throwaway test instance
	return m, alice, bob
}

func (m *mailcowEnv) req(method, path string, hdr http.Header, body string) (int, http.Header, []byte) {
	m.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, m.base+path, strings.NewReader(body))
	if err != nil {
		m.t.Fatal(err)
	}
	req.Header = hdr
	resp, err := m.hc.Do(req)
	if err != nil {
		m.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func (m *mailcowEnv) api(method, path, key string, body any) (int, []byte) {
	m.t.Helper()
	var s string
	if body != nil {
		b, _ := json.Marshal(body)
		s = string(b)
	}
	code, _, b := m.req(method, "/api/v1/"+path, http.Header{"X-API-Key": {key}, "Content-Type": {"application/json"}}, s)
	return code, b
}

func (m *mailcowEnv) dav(method, path string, u mcUser, hdr map[string]string, body string) (int, http.Header, []byte) {
	m.t.Helper()
	h := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(u.email+":"+u.pw))}}
	if body != "" {
		h.Set("Content-Type", "application/xml; charset=utf-8")
	}
	for k, v := range hdr {
		h.Set(k, v)
	}
	return m.req(method, path, h, body)
}

func (m *mailcowEnv) put(u mcUser, path, ctype, data string) {
	m.t.Helper()
	if code, _, b := m.dav(http.MethodPut, path, u, map[string]string{"Content-Type": ctype}, data); code != 201 && code != 204 {
		m.t.Fatalf("PUT %s: %d %.200s", path, code, b)
	}
}

func (m *mailcowEnv) del(u mcUser, path string) {
	if code, _, _ := m.dav(http.MethodDelete, path, u, nil, ""); code != 204 && code != 404 {
		m.t.Errorf("cleanup DELETE %s: %d", path, code)
	}
}

var (
	mcResp = regexp.MustCompile(`(?s)<D:response>.*?</D:response>`)
	mcHref = regexp.MustCompile(`<D:href>([^<]+)</D:href>`)
	mcETag = regexp.MustCompile(`<D:getetag>([^<]*)</D:getetag>`)
)

// etags lists href -> ETag of a collection's members.
func (m *mailcowEnv) etags(u mcUser, col string) map[string]string {
	m.t.Helper()
	code, _, b := m.dav("PROPFIND", col, u, map[string]string{"Depth": "1"},
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`)
	if code != 207 {
		m.t.Fatalf("PROPFIND %s: %d", col, code)
	}
	out := map[string]string{}
	for _, r := range mcResp.FindAllString(string(b), -1) {
		h, e := mcHref.FindStringSubmatch(r), mcETag.FindStringSubmatch(r)
		if h != nil && e != nil && strings.TrimRight(h[1], "/") != strings.TrimRight(col, "/") {
			out[h[1]] = e[1]
		}
	}
	return out
}

func (m *mailcowEnv) messages(email string) int {
	m.t.Helper()
	code, b := m.api(http.MethodGet, "get/mailbox/"+email, m.key, nil)
	var mb struct {
		Messages int `json:"messages"`
	}
	if code != 200 || json.Unmarshal(b, &mb) != nil {
		m.t.Fatalf("get/mailbox %s: %d", email, code)
	}
	return mb.Messages
}

func mcFold(s string) string {
	var b strings.Builder
	for len(s) > 74 {
		b.WriteString(s[:74] + "\r\n ")
		s = s[74:]
	}
	return b.String() + s
}

func mcCount(t *testing.T, st *store.Store, colID int64) int {
	t.Helper()
	items, _, err := st.VisibleItems(context.Background(), admin, colID, store.ItemFilter{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return len(items)
}

func TestMailcow(t *testing.T) {
	mc, alice, bob := newMailcow(t)
	ctx := context.Background()

	// 1. Provider API with the read-only key.
	pcfg := provider.Config{Kind: provider.KindMailcow, BaseURL: mc.base, APIKey: mc.key, TLSSkipVerify: mc.insecure, UserAgent: "archiver-test"}
	p, err := provider.New(pcfg)
	if err != nil {
		t.Fatal(err)
	}
	accs, err := p.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byEmail := map[string]provider.RemoteAccount{}
	for _, a := range accs {
		byEmail[a.Email] = a
	}
	for _, u := range []mcUser{alice, bob} {
		if a, ok := byEmail[u.email]; !ok || !a.Active || a.Kind != "user" || a.Domain == "" {
			t.Fatalf("listing: %s = %+v (all: %+v)", u.email, a, accs)
		}
	}
	bad := pcfg
	bad.APIKey = "invalid-" + stalwarttest.Rand(8) // one failed attempt only (fail2ban)
	pb, _ := provider.New(bad)
	if _, err := pb.ListAccounts(ctx); provider.KindOf(err) != provider.ErrUnauthorized {
		t.Fatalf("bad key: %v", err)
	}
	if code, b := mc.api(http.MethodPost, "edit/fail2ban", mc.key, map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("read-only key could write: %d %s", code, b)
	}

	// 2. Fixture in fresh collections of alice (removed at the end).
	sfx := strings.ToLower(stalwarttest.Rand(6))
	home := func(u mcUser, kind string) string { return "/SOGo/dav/" + u.email + "/" + kind + "/" }
	cal, book, gcal := home(alice, "Calendar")+"mct-"+sfx+"/", home(alice, "Contacts")+"mct-"+sfx+"/", home(alice, "Calendar")+"mcg-"+sfx+"/"
	t.Cleanup(func() {
		mc.del(alice, cal)
		mc.del(alice, book)
		mc.del(alice, gcal)
	})
	for _, c := range []string{cal, gcal} {
		if code, _, b := mc.dav("MKCALENDAR", c, alice, nil, `<?xml version="1.0"?><c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:set><d:prop><d:displayname>Test Ü `+sfx+`</d:displayname></d:prop></d:set></c:mkcalendar>`); code != 201 {
			t.Fatalf("MKCALENDAR %d %s", code, b)
		}
	}
	if code, _, b := mc.dav("MKCOL", book, alice, nil, `<?xml version="1.0"?><d:mkcol xmlns:d="DAV:" xmlns:a="urn:ietf:params:xml:ns:carddav"><d:set><d:prop><d:resourcetype><d:collection/><a:addressbook/></d:resourcetype></d:prop></d:set></d:mkcol>`); code != 201 {
		t.Fatalf("MKCOL %d %s", code, b)
	}
	uid := func(s string) string { return s + "-" + sfx }
	ics, vcf := "text/calendar; charset=utf-8", "text/vcard; charset=utf-8"
	ev := func(id, summary, extra string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid(id) +
			"\r\nDTSTAMP:20261201T100000Z\r\nDTSTART:20261210T100000Z\r\nDTEND:20261210T110000Z\r\nSUMMARY:" + summary + "\r\n" + extra +
			"END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	series := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid("r1") +
		"\r\nDTSTAMP:20261201T100000Z\r\nDTSTART:20261207T080000Z\r\nDTEND:20261207T083000Z\r\nRRULE:FREQ=WEEKLY;COUNT=5\r\nSUMMARY:Jour fixe\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:" + uid("r1") + "\r\nDTSTAMP:20261201T100000Z\r\nRECURRENCE-ID:20261214T080000Z\r\nDTSTART:20261214T090000Z\r\nDTEND:20261214T093000Z\r\nSUMMARY:Jour fixe (verschoben)\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	photo := make([]byte, 300<<10)
	_, _ = rand.Read(photo)
	mc.put(alice, cal+"e1.ics", ics, ev("e1", "Planung Größe", ""))
	mc.put(alice, cal+"e2.ics", ics, ev("e2", "Retro", ""))
	mc.put(alice, cal+"r1.ics", ics, series)
	mc.put(alice, cal+"t1.ics", ics, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:"+uid("t1")+"\r\nDTSTAMP:20261201T100000Z\r\nSUMMARY:Steuern\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")
	mc.put(alice, book+"c1.vcf", vcf, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:"+uid("c1")+"\r\nFN:Zoë Ångström\r\nN:Ångström;Zoë;;;\r\nEND:VCARD\r\n")
	mc.put(alice, book+"c2.vcf", vcf, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:"+uid("c2")+"\r\nFN:Max Mustermann\r\nN:Mustermann;Max;;;\r\n"+
		mcFold("PHOTO;ENCODING=b;TYPE=JPEG:"+base64.StdEncoding.EncodeToString(photo))+"\r\nEND:VCARD\r\n")
	for i := range 4 {
		mc.put(alice, gcal+"g"+string(rune('0'+i))+".ics", ics, ev("g"+string(rune('0'+i)), "Guard", ""))
	}

	// 3. Archiver setup: one server (read-only key), alice and bob with app passwords.
	pool := dbtest.Pool(t)
	box, _ := secrets.New(bytes.Repeat([]byte{5}, 32))
	st := &store.Store{Pool: pool}
	log := slog.New(slog.DiscardHandler)
	sy := syncer.New(st, box, syncer.Options{Logger: log, DeleteGuardMin: 2})
	eng := restore.New(st, box, sy.ServerSlot, restore.Options{Instance: "mc", RetryBase: 50 * time.Millisecond, Logger: log})
	srv, err := st.CreateServer(ctx, "test", store.Server{Kind: "mailcow", Name: "mailcow", BaseURL: mc.base, TLSSkipVerify: mc.insecure})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(u mcUser, pw string) int64 {
		id, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: u.email, AuthMode: "app_password",
			Username: u.email, PrincipalURL: provider.PrincipalURL(provider.KindMailcow, u.email)}, pw)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	accA, accB := mk(alice, alice.pw), mk(bob, bob.pw)
	_ = st.SetRestoreCredential(ctx, "test", box, accA, "app_password", alice.email, alice.pw)
	_ = st.SetRestoreCredential(ctx, "test", box, accB, "app_password", bob.email, bob.pw)
	e := &env{t: t, st: st, box: box, sy: sy, eng: eng, acc: accA}
	syncSum := func(acc int64) *syncer.Summary {
		t.Helper()
		for range 50 {
			sum, err := sy.SyncAccount(ctx, acc, "test")
			if errors.Is(err, syncer.ErrBusy) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			return sum
		}
		t.Fatal("sync busy")
		return nil
	}

	// 4. Initial sync: discovery via the principal hint, all collections incl. the GAL.
	sum := syncSum(accA)
	if sum.Status != "success" {
		t.Fatalf("initial sync %+v", sum)
	}
	colCal, colBook, colGuard := e.collection(cal), e.collection(book), e.collection(gcal)
	cols, _ := st.VisibleCollections(ctx, admin, accA)
	for _, c := range cols {
		if provider.SkipCollection(provider.KindMailcow, alice.email, c.Href) {
			t.Fatalf("global address list archived: %s", c.Href)
		}
	}
	for _, want := range []string{"/Calendar/personal/", "/Contacts/personal/"} { // SOGo's personal calendar is also the schedule outbox
		if !slices.ContainsFunc(cols, func(c store.CollectionView) bool { return strings.HasSuffix(c.Href, want) }) {
			t.Fatalf("%s not archived: %+v", want, cols)
		}
	}
	if n := mcCount(t, st, colCal); n != 4 {
		t.Fatalf("calendar items %d", n)
	}
	if n := mcCount(t, st, colBook); n != 2 {
		t.Fatalf("contacts %d", n)
	}
	var fields int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM items i JOIN item_versions v ON v.id=i.current_version_id
		WHERE i.collection_id IN ($1,$2) AND (v.summary IN ('Planung Größe','Jour fixe','Steuern') OR v.fn='Zoë Ångström')`, colCal, colBook).Scan(&fields)
	if fields != 4 {
		t.Fatalf("extracted fields: %d", fields)
	}
	var token string
	_ = pool.QueryRow(ctx, `SELECT sync_token FROM collections WHERE id=$1`, colCal).Scan(&token)
	if token == "" {
		t.Fatal("no sync token stored for a SOGo calendar")
	}

	// 5. Incremental: modify, delete, unchanged.
	mc.put(alice, cal+"e1.ics", ics, ev("e1", "Planung Größe (verschoben)", ""))
	if code, _, _ := mc.dav(http.MethodDelete, cal+"e2.ics", alice, nil, ""); code != 204 {
		t.Fatalf("DELETE %d", code)
	}
	if sum = syncSum(accA); sum.Status != "success" || sum.Changed != 1 || sum.Deleted != 1 || sum.New != 0 {
		t.Fatalf("incremental sync %+v", sum)
	}
	if sum = syncSum(accA); sum.Changed+sum.Deleted+sum.New != 0 {
		t.Fatalf("unchanged sync %+v", sum)
	}

	// 6. Invalid sync token: falls back to a full listing, nothing deleted or duplicated.
	if _, err := pool.Exec(ctx, `UPDATE collections SET sync_token='http://invalid.example/ns/sync/1' WHERE id=$1`, colCal); err != nil {
		t.Fatal(err)
	}
	if sum = syncSum(accA); sum.Status != "success" || sum.Changed+sum.Deleted+sum.New != 0 || mcCount(t, st, colCal) != 3 {
		t.Fatalf("sync after token invalidation %+v (items %d)", sum, mcCount(t, st, colCal))
	}

	// 7. Deletion guard: 3 of 4 gone (> 50 % and > 2) is not applied.
	for i := range 3 {
		mc.del(alice, gcal+"g"+string(rune('0'+i))+".ics")
	}
	sum = syncSum(accA)
	if mcCount(t, st, colGuard) != 4 || sum.Status == "success" {
		t.Fatalf("guard: %+v, items %d", sum, mcCount(t, st, colGuard))
	}
	t.Logf("guard run: status %s, errors %v", sum.Status, sum.Errors)
	for i := range 3 { // back again: the guard clears and nothing was lost
		mc.put(alice, gcal+"g"+string(rune('0'+i))+".ics", ics, ev("g"+string(rune('0'+i)), "Guard", ""))
	}
	if sum = syncSum(accA); sum.Status != "success" || mcCount(t, st, colGuard) != 4 {
		t.Fatalf("after guard %+v", sum)
	}

	// 8. Wrong app password: clear auth error without the secret.
	wrongPW := "Wrong-" + stalwarttest.Rand(10)
	accW := mk(mcUser{"carol@" + strings.SplitN(alice.email, "@", 2)[1], ""}, wrongPW)
	if sw := syncSum(accW); sw.Status != "failed" || !strings.Contains(strings.Join(sw.Errors, " "), "401") || strings.Contains(strings.Join(sw.Errors, " "), wrongPW) {
		t.Fatalf("wrong password: %+v", sw)
	}

	// 9. Restore on SOGo. A live meeting first (baseline for scheduling side effects).
	// Each run leaves one invitation mail in bob's INBOX and, from the cleanup
	// of bob's copy, one decline in alice's (SOGo ignores Schedule-Reply: F).
	bobCal := home(bob, "Calendar") + "personal/"
	bobBefore, msgBefore := mc.etags(bob, bobCal), mc.messages(bob.email)
	mc.put(alice, cal+"m1.ics", ics, ev("m1", "Meeting", "ORGANIZER:mailto:"+alice.email+"\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:"+bob.email+"\r\n"))
	t.Cleanup(func() {
		for h := range mc.etags(bob, bobCal) {
			if _, ok := bobBefore[h]; !ok {
				mc.del(bob, h)
			}
		}
	})
	time.Sleep(5 * time.Second)
	bobLive, msgLive := mc.etags(bob, bobCal), mc.messages(bob.email)
	var bobLiveRaw []byte
	for h := range bobLive {
		_, _, bobLiveRaw = mc.dav(http.MethodGet, h, bob, nil, "")
	}
	t.Logf("live meeting PUT: bob calendar %d -> %d entries, bob messages %d -> %d", len(bobBefore), len(bobLive), msgBefore, msgLive)
	e.sync()
	origBefore := mc.etags(alice, cal)

	restored := map[string]mcUser{}
	t.Cleanup(func() {
		for h, u := range restored {
			mc.del(u, h)
		}
	})
	j := e.run(restore.Request{CollectionID: colCal, StripScheduling: true})
	if j.CollectionHref != "" {
		restored[j.CollectionHref] = alice
	}
	if j.Status != store.JobDone || j.Written != 4 || len(j.Splits) != 0 || !strings.HasPrefix(j.CollectionHref, home(alice, "Calendar")) {
		t.Fatalf("calendar restore %+v", j) // e1 v2, r1, t1, m1; SOGo calendars take VEVENT and VTODO
	}
	if got := mc.etags(alice, j.CollectionHref); len(got) != 4 {
		t.Fatalf("restored members %v", got)
	}
	for _, u := range []string{"e1", "r1", "m1"} {
		_, _, b := mc.dav(http.MethodGet, j.CollectionHref+url.PathEscape(uid(u))+".ics", alice, nil, "")
		if !strings.Contains(string(b), "UID:"+uid(u)) {
			t.Errorf("read-back %s: %.300s", u, b)
		}
		if u == "r1" && !strings.Contains(string(b), "RECURRENCE-ID") {
			t.Errorf("override lost: %s", b)
		}
	}
	if after := mc.etags(alice, cal); !mapsEqual(after, origBefore) {
		t.Fatalf("original changed: %v -> %v", origBefore, after)
	}
	time.Sleep(5 * time.Second)
	if bobNow, msgNow := mc.etags(bob, bobCal), mc.messages(bob.email); !mapsEqual(bobNow, bobLive) || msgNow != msgLive {
		for h := range bobNow {
			_, _, b := mc.dav(http.MethodGet, h, bob, nil, "")
			t.Logf("bob %s: before %s now %s\n%s", h, bobLive[h], bobNow[h], b)
		}
		t.Logf("bob live content: %s", bobLiveRaw)
		t.Fatalf("restore had a scheduling side effect: calendar %d -> %d, messages %d -> %d", len(bobLive), len(bobNow), msgLive, msgNow)
	}

	// SOGo ignores If-None-Match: * (overwrites); restore relies on fresh collections + unique names.
	name := url.PathEscape(uid("e1")) + ".ics"
	code, _, _ := mc.dav(http.MethodPut, j.CollectionHref+name, alice, map[string]string{"If-None-Match": "*", "Content-Type": ics}, ev("e1", "Planung Größe (verschoben)", ""))
	t.Logf("second PUT with If-None-Match: * on an existing member: %d", code)

	// UID conflict inside one collection (SOGo: 409) -> new UID for the duplicate.
	e.sync()
	dup := e.run(restore.Request{ItemIDs: []int64{e.item(colCal, uid("e1")), e.item(e.collection(j.CollectionHref), uid("e1"))}, StripScheduling: true})
	if dup.CollectionHref != "" {
		restored[dup.CollectionHref] = alice
	}
	items, _, _ := st.RestoreJobItems(ctx, dup.ID, false, 0, 10)
	renamed := 0
	for _, it := range items {
		if it.NewUID != "" {
			renamed++
		}
	}
	if dup.Status != store.JobDone || dup.Written != 2 || renamed != 1 {
		t.Fatalf("duplicate UID: %+v, renamed %d", dup, renamed)
	}

	// Address book (extended MKCOL; SOGo keeps no displayname/description) incl. the large photo.
	jb := e.run(restore.Request{CollectionID: colBook})
	if jb.CollectionHref != "" {
		restored[jb.CollectionHref] = alice
	}
	if jb.Status != store.JobDone || jb.Written != 2 || len(mc.etags(alice, jb.CollectionHref)) != 2 {
		t.Fatalf("address book restore %+v", jb)
	}

	// Into bob's account with bob's restore credential.
	jo := e.run(restore.Request{CollectionID: colBook, TargetAccountID: accB})
	if jo.CollectionHref != "" {
		restored[jo.CollectionHref] = bob
	}
	if jo.Status != store.JobDone || !strings.HasPrefix(jo.CollectionHref, home(bob, "Contacts")) || len(mc.etags(bob, jo.CollectionHref)) != 2 {
		t.Fatalf("restore into bob %+v", jo)
	}

	// 10. Optional: mailbox lifecycle with the read-write key (active=2, removal).
	if mc.rw != "" {
		mailboxLifecycle(t, mc, p, strings.SplitN(alice.email, "@", 2)[1])
	}
}

func mailboxLifecycle(t *testing.T, mc *mailcowEnv, p provider.Provider, domain string) {
	ctx := context.Background()
	local := "mct" + strings.ToLower(stalwarttest.Rand(6))
	u := mcUser{local + "@" + domain, "Mct-" + stalwarttest.Rand(16)}
	ok := func(what string, code int, b []byte) {
		t.Helper()
		if code != 200 || !bytes.Contains(b, []byte(`"success"`)) {
			t.Fatalf("%s: %d %.300s", what, code, b)
		}
	}
	code, b := mc.api(http.MethodPost, "add/mailbox", mc.rw, map[string]any{"local_part": local, "domain": domain, "name": "Temp Ü",
		"quota": "10", "password": u.pw, "password2": u.pw, "active": "1", "force_pw_update": "0", "tls_enforce_in": "0", "tls_enforce_out": "0"})
	ok("add mailbox", code, b)
	t.Cleanup(func() { mc.api(http.MethodPost, "delete/mailbox", mc.rw, []string{u.email}) })
	app := mcUser{u.email, "App-" + stalwarttest.Rand(16)}
	code, b = mc.api(http.MethodPost, "add/app-passwd", mc.rw, map[string]any{"username": u.email, "app_name": "archiver-test",
		"app_passwd": app.pw, "app_passwd2": app.pw, "active": "1", "protocols": []string{"dav_access"}})
	ok("add app password", code, b)
	find := func() (provider.RemoteAccount, bool) {
		accs, err := p.ListAccounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(accs, func(a provider.RemoteAccount) bool { return a.Email == u.email })
		if i < 0 {
			return provider.RemoteAccount{}, false
		}
		return accs[i], true
	}
	if a, found := find(); !found || !a.Active || a.Name != "Temp Ü" {
		t.Fatalf("new mailbox %+v %v", a, found)
	}
	prop := func() int {
		code, _, _ := mc.dav("PROPFIND", "/SOGo/dav/"+u.email+"/", app, map[string]string{"Depth": "0"}, "")
		return code
	}
	if c := prop(); c != 207 {
		t.Fatalf("DAV with the new app password: %d", c)
	}
	code, b = mc.api(http.MethodPost, "edit/mailbox", mc.rw, map[string]any{"items": []string{u.email}, "attr": map[string]any{"active": "2"}})
	ok("set active=2", code, b)
	a, _ := find()
	c := prop()
	t.Logf("active=2: listed active=%v, DAV PROPFIND %d", a.Active, c)
	if a.Active {
		t.Fatal("active=2 shown as active")
	}
	code, b = mc.api(http.MethodPost, "delete/mailbox", mc.rw, []string{u.email})
	ok("delete mailbox", code, b)
	if _, found := find(); found {
		t.Fatal("deleted mailbox still listed")
	}
	now, err := p.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	removed := jobs.FindRemoved(now, []store.ServerAccount{{ID: 1, Email: u.email, Enabled: true, RemoteID: u.email}})
	if len(removed) != 1 {
		t.Fatalf("FindRemoved %+v", removed)
	}
}
