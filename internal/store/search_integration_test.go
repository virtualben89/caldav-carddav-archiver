// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

func vevent(uid, summary, dtstart, extra string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nSUMMARY:" + summary +
		"\r\nDTSTART:" + dtstart + "\r\n" + extra + "END:VEVENT\r\nEND:VCALENDAR\r\n")
}

func vcard(uid, fn, email string) []byte {
	return []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + fn + "\r\nEMAIL:" + email + "\r\nEND:VCARD\r\n")
}

type searchFixture struct {
	st                 *Store
	accA, accB         int64
	calA, cardA, calB  int64
	admin, user, other Viewer
}

// newSearchFixture: account A (calendar + address book) is assigned to
// "user"; account B is only visible to admins.
func newSearchFixture(t *testing.T) searchFixture {
	t.Helper()
	ctx := context.Background()
	st := &Store{Pool: dbtest.Pool(t)}
	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	f := searchFixture{st: st, admin: Viewer{Admin: true}}
	srv, err := st.CreateServer(ctx, "test", Server{Kind: "generic", Name: "s", BaseURL: "https://dav.example"})
	must(t, err)
	f.accA, err = st.CreateAccount(ctx, "test", box, Account{ServerID: srv, Email: "a@example.com", AuthMode: "app_password", Username: "a"}, "pw")
	must(t, err)
	f.accB, err = st.CreateAccount(ctx, "test", box, Account{ServerID: srv, Email: "b@example.com", AuthMode: "app_password", Username: "b"}, "pw")
	must(t, err)
	f.calA, err = st.UpsertCollection(ctx, f.accA, RemoteCollection{Kind: "calendar", Href: "/a/cal/", DisplayName: "Arbeit"})
	must(t, err)
	f.cardA, err = st.UpsertCollection(ctx, f.accA, RemoteCollection{Kind: "addressbook", Href: "/a/card/", DisplayName: "Kontakte"})
	must(t, err)
	f.calB, err = st.UpsertCollection(ctx, f.accB, RemoteCollection{Kind: "calendar", Href: "/b/cal/", DisplayName: "Geheim"})
	must(t, err)
	uid, err := st.CreateUser(ctx, "test", User{Username: "user", Role: RoleUser, PasswordHash: "x"})
	must(t, err)
	must(t, st.SetUserAccounts(ctx, "test", uid, []int64{f.accA}))
	f.user = Viewer{UserID: uid}
	oid, err := st.CreateUser(ctx, "test", User{Username: "other", Role: RoleUser, PasswordHash: "x"})
	must(t, err)
	f.other = Viewer{UserID: oid}

	store := func(col int64, href string, data []byte) {
		t.Helper()
		_, err := st.StoreBatch(ctx, col, []Fetched{{Href: href, ETag: "e", Data: data}})
		must(t, err)
	}
	store(f.calA, "/a/cal/1.ics", vevent("1", "Besprechung mit Renée", "20261210T090000Z", "LOCATION:Café Müller\r\n"))
	store(f.calA, "/a/cal/2.ics", vevent("2", "Quarterly planning meeting", "20260301T090000Z", "DESCRIPTION:budget review and hiring\r\n"))
	store(f.calA, "/a/cal/3.ics", vevent("3", "Old title Zebra", "20261215T090000Z", ""))
	store(f.calA, "/a/cal/3.ics", vevent("3", "New title Giraffe", "20261215T090000Z", "")) // version 2
	store(f.calA, "/a/cal/4.ics", vevent("4", "Deleted dentist appointment", "20261220T090000Z", ""))
	_, err = st.MarkItemsDeleted(ctx, f.calA, []string{"/a/cal/4.ics"})
	must(t, err)
	store(f.cardA, "/a/card/1.vcf", vcard("c1", "Jürgen Weiß", "juergen@example.org"))
	store(f.calB, "/b/cal/1.ics", vevent("b1", "Besprechung geheim Renée", "20261210T090000Z", ""))
	store(f.calB, "/b/cal/2.ics", vevent("b2", "Zebra secret", "20261210T090000Z", ""))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func titles(t *testing.T, f searchFixture, v Viewer, q SearchQuery) []string {
	t.Helper()
	q.Trgm = true
	res, err := f.st.Search(context.Background(), v, q)
	must(t, err)
	var out []string
	for _, h := range res.Hits {
		out = append(out, h.Title)
	}
	sort.Strings(out)
	if len(out) != res.Total {
		t.Fatalf("total %d != %d hits", res.Total, len(out))
	}
	return out
}

func TestSearch(t *testing.T) {
	f := newSearchFixture(t)
	if ok, err := f.st.HasTrigramIndex(context.Background()); err != nil || !ok {
		t.Fatalf("trigram index missing: %v", err)
	}
	day := func(s string) *time.Time { d, _ := time.Parse(time.DateOnly, s); return &d }
	for _, tc := range []struct {
		name string
		v    Viewer
		q    SearchQuery
		want string
	}{
		{"accent folding", f.user, SearchQuery{Text: "Renee"}, "Besprechung mit Renée"},
		{"accent in query", f.user, SearchQuery{Text: "café"}, "Besprechung mit Renée"},
		{"prefix", f.user, SearchQuery{Text: "Besprech"}, "Besprechung mit Renée"},
		{"phrase", f.user, SearchQuery{Text: `"planning meeting"`}, "Quarterly planning meeting"},
		{"phrase order matters", f.user, SearchQuery{Text: `"meeting planning"`}, ""},
		{"OR", f.user, SearchQuery{Text: "giraffe OR budget"}, "New title Giraffe|Quarterly planning meeting"},
		{"exclusion", f.user, SearchQuery{Text: "title -giraffe"}, ""},
		{"description", f.user, SearchQuery{Text: "hiring"}, "Quarterly planning meeting"},
		{"contact umlaut", f.user, SearchQuery{Text: "jurgen weiss"}, "Jürgen Weiß"}, // unaccent folds ß to ss
		{"contact fn", f.user, SearchQuery{Text: "Jürgen"}, "Jürgen Weiß"},
		{"contact email prefix", f.user, SearchQuery{Text: "juergen"}, "Jürgen Weiß"},
		{"old version not current", f.user, SearchQuery{Text: "zebra"}, ""},
		{"old version all scope", f.user, SearchQuery{Text: "zebra", AllVersions: true}, "Old title Zebra"},
		{"deleted hidden", f.user, SearchQuery{Text: "dentist"}, ""},
		{"deleted included", f.user, SearchQuery{Text: "dentist", IncludeDeleted: true}, "Deleted dentist appointment"},
		{"kind filter", f.user, SearchQuery{Text: "", Kind: "contact"}, "Jürgen Weiß"},
		{"date range", f.user, SearchQuery{From: day("2026-12-01"), To: day("2026-12-16"), Kind: "event"}, "Besprechung mit Renée|New title Giraffe"},
		{"date range keeps contacts", f.user, SearchQuery{Text: "Jürgen", From: day("2020-01-01"), To: day("2020-01-02")}, "Jürgen Weiß"},
		{"trigram substring", f.user, SearchQuery{Text: "sprechun"}, "Besprechung mit Renée"},
		{"trigram typo", f.user, SearchQuery{Text: "Besprechnug"}, "Besprechung mit Renée"},
		{"admin sees all", f.admin, SearchQuery{Text: "Renee"}, "Besprechung geheim Renée|Besprechung mit Renée"},
		// RBAC: never a hit from an unassigned account, whatever the filters say.
		{"user no foreign hits", f.user, SearchQuery{Text: "geheim"}, ""},
		{"user foreign account filter", f.user, SearchQuery{Text: "Renee", AccountID: f.accB}, ""},
		{"user foreign collection filter", f.user, SearchQuery{Text: "Renee", CollectionID: f.calB}, ""},
		{"user foreign all versions", f.user, SearchQuery{Text: "zebra", AllVersions: true, IncludeDeleted: true, AccountID: f.accB}, ""},
		{"user foreign trigram", f.user, SearchQuery{Text: "geheimm", AllVersions: true}, ""},
		{"user foreign empty query", f.user, SearchQuery{CollectionID: f.calB, IncludeDeleted: true, AllVersions: true}, ""},
		{"unassigned user", f.other, SearchQuery{Text: "Renee", AllVersions: true, IncludeDeleted: true}, ""},
		{"own collection filter", f.user, SearchQuery{Text: "title", CollectionID: f.calA}, "New title Giraffe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(titles(t, f, tc.v, tc.q), "|"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	// All-versions hit reports version 1 of 2 and is not current; snippet is highlighted.
	res, err := f.st.Search(context.Background(), f.user, SearchQuery{Text: "zebra", AllVersions: true})
	must(t, err)
	if h := res.Hits[0]; h.Current || h.VersionNo != 1 || h.Versions != 2 || !strings.Contains(h.Snippet, HLStart+"Zebra"+HLStop) {
		t.Fatalf("all-versions hit: %+v", h)
	}
	// Snippet highlights the accented original for a folded query.
	res, err = f.st.Search(context.Background(), f.user, SearchQuery{Text: "renee"})
	must(t, err)
	if !strings.Contains(res.Hits[0].Snippet, HLStart+"Renée"+HLStop) || res.Mode != ModeFTS {
		t.Fatalf("snippet %q", res.Hits[0].Snippet)
	}
	// Short texts are shown in full (no dropped words, no ellipsis); the title is highlighted too.
	if got, want := res.Hits[0].Snippet, "Besprechung mit "+HLStart+"Renée"+HLStop+" · Café Müller"; got != want {
		t.Fatalf("short snippet %q, want %q", got, want)
	}
	if got, want := res.Hits[0].TitleHL, "Besprechung mit "+HLStart+"Renée"+HLStop; got != want {
		t.Fatalf("title highlight %q, want %q", got, want)
	}
	// Long texts are cut with an ellipsis at the open ends.
	long := strings.Repeat("filler ", 60) + "needle " + strings.Repeat("filler ", 60)
	_, err = f.st.StoreBatch(context.Background(), f.calA, []Fetched{{Href: "/a/cal/long.ics", ETag: "e",
		Data: vevent("long", "Long one", "20261220T090000Z", "DESCRIPTION:"+long+"\r\n")}})
	must(t, err)
	res, err = f.st.Search(context.Background(), f.user, SearchQuery{Text: "needle"})
	must(t, err)
	if s := res.Hits[0].Snippet; !strings.HasPrefix(s, "… ") || !strings.HasSuffix(s, " …") || !strings.Contains(s, HLStart+"needle"+HLStop) {
		t.Fatalf("long snippet %q", s)
	}
	// Without the trigram fallback, substrings find nothing.
	res, err = f.st.Search(context.Background(), f.user, SearchQuery{Text: "sprechun"})
	must(t, err)
	if res.Total != 0 {
		t.Fatal("trigram used although disabled")
	}
	// Short terms skip trigram search.
	res, err = f.st.Search(context.Background(), f.user, SearchQuery{Text: "xq", Trgm: true})
	must(t, err)
	if res.Total != 0 || res.Mode != ModeFTS {
		t.Fatalf("short term: %+v", res)
	}
	// Letters that unaccent folds into tsquery syntax ("ŉ" -> "'n") or
	// backslashes must not break the prefix query.
	for _, q := range []string{"ŉ", "renée ŉ", "ŉŉ x"} {
		if _, err := f.st.Search(context.Background(), f.user, SearchQuery{Text: q, Trgm: true}); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	res, err = f.st.Search(context.Background(), f.user, SearchQuery{Text: "Renée"})
	must(t, err)
	if res.Total == 0 {
		t.Fatal("folded prefix query finds nothing")
	}
}

// TestSearchRecurringDateFilter: a series matches a date range if any
// occurrence falls into it; EXDATE, overrides and the Outlook time zone count.
func TestSearchRecurringDateFilter(t *testing.T) {
	f := newSearchFixture(t)
	ctx := context.Background()
	series := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTIMEZONE\r\nTZID:W. Europe Standard Time\r\nBEGIN:STANDARD\r\nDTSTART:16010101T030000\r\n" +
		"TZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nRRULE:FREQ=YEARLY;BYDAY=-1SU;BYMONTH=10\r\nEND:STANDARD\r\nBEGIN:DAYLIGHT\r\n" +
		"DTSTART:16010101T020000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nRRULE:FREQ=YEARLY;BYDAY=-1SU;BYMONTH=3\r\nEND:DAYLIGHT\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:rec\r\nSUMMARY:Weekly standup\r\nDTSTART;TZID=W. Europe Standard Time:20260105T093000\r\n" +
		"DTEND;TZID=W. Europe Standard Time:20260105T094500\r\nRRULE:FREQ=WEEKLY;BYDAY=MO\r\n" +
		"EXDATE;TZID=W. Europe Standard Time:20260706T093000\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:rec\r\nSUMMARY:Weekly standup (moved)\r\nRECURRENCE-ID;TZID=W. Europe Standard Time:20260713T093000\r\n" +
		"DTSTART;TZID=W. Europe Standard Time:20260714T150000\r\nDTEND;TZID=W. Europe Standard Time:20260714T151500\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	_, err := f.st.StoreBatch(ctx, f.calA, []Fetched{{Href: "/a/cal/rec.ics", ETag: "r", Data: []byte(series)}})
	must(t, err)
	berlin, _ := time.LoadLocation("Europe/Berlin")
	day := func(s string) *time.Time { d, _ := time.ParseInLocation(time.DateOnly, s, berlin); return &d }
	match := func(from, to string) bool { // [from, to] as whole days, like the search form
		end := day(to).AddDate(0, 0, 1)
		return slices.Contains(titles(t, f, f.user, SearchQuery{Text: "standup", From: day(from), To: &end}), "Weekly standup")
	}
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"2026-06-15", "2026-06-15", true},  // a Monday months after DTSTART
		{"2026-06-16", "2026-06-20", false}, // Tue-Sat: no occurrence
		{"2026-07-06", "2026-07-06", false}, // EXDATE
		{"2026-07-13", "2026-07-13", false}, // moved away by the override ...
		{"2026-07-14", "2026-07-14", true},  // ... to Tuesday
		{"2025-12-01", "2025-12-31", false}, // before DTSTART
		{"2031-03-03", "2031-03-03", true},  // far future Monday (open-ended series)
	} {
		if got := match(c.from, c.to); got != c.want {
			t.Errorf("%s..%s: %v, want %v", c.from, c.to, got, c.want)
		}
	}
	// DST: 09:30 Berlin is 07:30Z in summer; a range in UTC terms checks the conversion.
	inst := func(s string) *time.Time { x, _ := time.Parse(time.RFC3339, s); return &x }
	if hits := titles(t, f, f.user, SearchQuery{Text: "standup", From: inst("2026-06-15T07:20:00Z"), To: inst("2026-06-15T07:40:00Z")}); len(hits) != 1 {
		t.Fatalf("summer occurrence in UTC: %v", hits)
	}
	if hits := titles(t, f, f.user, SearchQuery{Text: "standup", From: inst("2026-06-15T08:20:00Z"), To: inst("2026-06-15T08:40:00Z")}); len(hits) != 0 {
		t.Fatalf("summer occurrence at the winter offset: %v", hits)
	}
}

// bulk adds n events "bulk entry <id>" (one version each) to the collection.
func bulk(t *testing.T, st *Store, col int64, n int) {
	t.Helper()
	ctx := context.Background()
	_, err := st.Pool.Exec(ctx, `
		WITH i AS (INSERT INTO items (collection_id, href, uid, kind)
			SELECT $1, '/bulk/' || g, 'bulk' || g, 'event' FROM generate_series(1, $2::int) g RETURNING id, href)
		INSERT INTO item_versions (item_id, version_no, sha256, raw, summary)
			SELECT id, 1, sha256(href::bytea), 'x', 'bulk entry ' || id FROM i`, col, n)
	must(t, err)
	_, err = st.Pool.Exec(ctx, `UPDATE items SET current_version_id = v.id FROM item_versions v
		WHERE v.item_id = items.id AND items.current_version_id IS NULL`)
	must(t, err)
}

func TestSearchPagingAndCap(t *testing.T) {
	f := newSearchFixture(t)
	ctx := context.Background()
	bulk(t, f.st, f.calA, 1100)
	res, err := f.st.Search(ctx, f.user, SearchQuery{Text: "bulk", Page: 2})
	must(t, err)
	if !res.Capped || res.Total != SearchMaxTotal || len(res.Hits) != SearchPageSize {
		t.Fatalf("cap: total %d capped %v hits %d", res.Total, res.Capped, len(res.Hits))
	}
	// Pages beyond the cap are clamped to the last reachable page.
	res, err = f.st.Search(ctx, f.user, SearchQuery{Text: "bulk", Page: 1000})
	must(t, err)
	if len(res.Hits) != SearchPageSize {
		t.Fatalf("clamped page: %d hits", len(res.Hits))
	}
}

func TestSearchTimeout(t *testing.T) {
	f := newSearchFixture(t)
	bulk(t, f.st, f.calA, 20000)
	old := searchTimeout
	searchTimeout = "1ms"
	t.Cleanup(func() { searchTimeout = old })
	if _, err := f.st.Search(context.Background(), f.admin, SearchQuery{Text: "entry", AllVersions: true, Page: 40}); !errors.Is(err, ErrSearchTimeout) {
		t.Fatalf("expected ErrSearchTimeout, got %v", err)
	}
}
