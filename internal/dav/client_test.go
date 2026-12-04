// SPDX-License-Identifier: AGPL-3.0-only

package dav_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
)

const ics = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:%v\r\nSUMMARY:%v\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func newClient(t *testing.T, url, pass string) (*dav.Client, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	c, err := dav.New(dav.Options{
		BaseURL: url, Username: "u", Password: pass, UserAgent: "test/1",
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, &logs
}

func fixtureServer(t *testing.T, file string) *httptest.Server {
	t.Helper()
	data, err := os.ReadFile("testdata/" + file) //nolint:gosec // fixed test fixture names
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func names(cols []dav.Collection) []string {
	var out []string
	for _, c := range cols {
		out = append(out, c.Kind+" "+c.Href)
	}
	sort.Strings(out)
	return out
}

func TestDiscoverFakeServer(t *testing.T) {
	s := davtest.New("u", "p")
	defer s.Close()
	s.AddCollection(&davtest.Collection{Href: "/dav/cal/work/", Kind: "calendar", Name: "Work", Comps: []string{"VEVENT"}})
	s.AddCollection(&davtest.Collection{Href: "/dav/cal/journal/", Kind: "calendar", Comps: []string{"VJOURNAL"}})
	s.AddCollection(&davtest.Collection{Href: "/dav/cal/inbox/", Kind: "calendar", Extra: "<C:schedule-inbox/>"})
	s.AddCollection(&davtest.Collection{Href: "/dav/card/contacts/", Kind: "addressbook", Name: "Contacts"})
	c, logs := newClient(t, s.URL, "p")
	cols, err := c.Discover(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"addressbook /dav/card/contacts/", "calendar /dav/cal/work/"}
	if got := names(cols); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if strings.Contains(logs.String(), "Authorization") || strings.Contains(logs.String(), "Basic ") {
		t.Fatal("credentials leaked into logs")
	}
	// Wrong password: error must not contain the secret.
	bad, _ := newClient(t, s.URL, "wrong-secret")
	_, err = bad.Discover(context.Background(), "")
	if err == nil || strings.Contains(err.Error(), "wrong-secret") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401 error without secret, got %v", err)
	}
}

func TestDiscoverPrincipalOverride(t *testing.T) {
	s := davtest.New("u", "p")
	defer s.Close()
	s.AddCollection(&davtest.Collection{Href: "/dav/cal/x/", Kind: "calendar", Comps: []string{"VTODO"}})
	c, _ := newClient(t, s.URL, "p")
	cols, err := c.Discover(context.Background(), "/dav/principal/")
	if err != nil || len(cols) != 1 {
		t.Fatalf("got %v %v", cols, err)
	}
	if s.CountRequests("PROPFIND /.well-known") != 0 {
		t.Fatal("well-known must not be used with an override")
	}
}

func TestStalwartFixture(t *testing.T) {
	srv := fixtureServer(t, "stalwart-calendar-home.xml")
	c, _ := newClient(t, srv.URL, "p")
	cols, err := c.Discover(context.Background(), "/dav/cal/alice%40example.test/")
	// The fixture has no principal props, so discovery finds no home.
	if err == nil {
		t.Fatalf("expected no-home error, got %v", cols)
	}
	cols, err = dav.ListCollectionsForTest(c, context.Background(), "/dav/cal/alice%40example.test/")
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 1 {
		t.Fatalf("want 1 calendar, got %+v", cols)
	}
	got := cols[0]
	if got.Href != "/dav/cal/alice@example.test/default/" || got.DisplayName != "Stalwart Calendar (alice@example.test)" ||
		got.CTag != `"1"` || got.SyncToken != "urn:stalwart:davsync:1" || len(got.Components) != 11 || got.Color != "" {
		t.Fatalf("unexpected collection %+v", got)
	}
}

func TestSOGoFixture(t *testing.T) {
	srv := fixtureServer(t, "sogo-calendar-home.xml")
	c, _ := newClient(t, srv.URL, "p")
	cols, err := dav.ListCollectionsForTest(c, context.Background(), "/SOGo/dav/alice%40example.com/Calendar/")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"calendar /SOGo/dav/alice@example.com/Calendar/no-components/",
		"calendar /SOGo/dav/alice@example.com/Calendar/personal/",
		"calendar /SOGo/dav/alice@example.com/Calendar/tasks-only/",
	}
	if got := names(cols); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for _, col := range cols {
		if strings.HasSuffix(col.Href, "/personal/") &&
			(col.Description != "Mein Kalender" || col.Color != "#AAAAAAFF" || col.SyncToken != "1733312345") {
			t.Fatalf("personal props: %+v", col)
		}
	}
}

func TestSyncFixtures(t *testing.T) {
	for file, want := range map[string]dav.SyncResult{
		"stalwart-sync-deleted.xml": { //nolint:gosec // G101: a sync token, not a credential
			Changed: []dav.Resource{{Href: "/dav/cal/alice@example.test/default/ev2.ics", ETag: `"3194941490"`}},
			Deleted: []string{"/dav/cal/alice@example.test/default/ev1.ics"},
			Token:   "urn:stalwart:davsync:3",
		},
		"sogo-sync.xml": {
			Changed: []dav.Resource{{Href: "/SOGo/dav/alice@example.com/Calendar/personal/A1B2-C3D4.ics", ETag: `"gcs00000001"`}},
			Deleted: []string{"/SOGo/dav/alice@example.com/Calendar/personal/gone-1.ics", "/SOGo/dav/alice@example.com/Calendar/personal/gone-2.ics"},
			Token:   "1733399999",
		},
	} {
		srv := fixtureServer(t, file)
		c, _ := newClient(t, srv.URL, "p")
		got, err := c.SyncCollection(context.Background(), "/x/", "old")
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if !reflect.DeepEqual(*got, want) {
			t.Fatalf("%s:\ngot  %+v\nwant %+v", file, *got, want)
		}
	}
}

func TestSyncCollectionTruncationAndInvalidToken(t *testing.T) {
	s := davtest.New("u", "p")
	defer s.Close()
	col := "/dav/cal/c/"
	s.AddCollection(&davtest.Collection{Href: col, Kind: "calendar", Comps: []string{"VEVENT"}})
	for i := range 5 {
		s.Put(col, fmt.Sprintf("%d.ics", i), fmt.Sprintf(ics, i, "x"))
	}
	s.SyncPage = 2
	c, _ := newClient(t, s.URL, "p")
	res, err := c.SyncCollection(context.Background(), col, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Changed) != 5 || s.CountRequests("REPORT") != 3 {
		t.Fatalf("want 5 changes in 3 rounds, got %d in %d", len(res.Changed), s.CountRequests("REPORT"))
	}
	s.Delete(col, "0.ics")
	s.Put(col, "1.ics", fmt.Sprintf(ics, 1, "changed"))
	res2, err := c.SyncCollection(context.Background(), col, res.Token)
	if err != nil || len(res2.Changed) != 1 || len(res2.Deleted) != 1 || res2.Deleted[0] != col+"0.ics" {
		t.Fatalf("incremental: %+v %v", res2, err)
	}
	s.InvalidateTokens()
	if _, err := c.SyncCollection(context.Background(), col, res2.Token); !errors.Is(err, dav.ErrInvalidSyncToken) {
		t.Fatalf("want ErrInvalidSyncToken, got %v", err)
	}
}

func TestListAndFetch(t *testing.T) {
	s := davtest.New("u", "p")
	defer s.Close()
	col := "/dav/card/a/"
	s.AddCollection(&davtest.Collection{Href: col, Kind: "addressbook"})
	card := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:A\r\nEND:VCARD\r\n"
	s.Put(col, "a.vcf", card)
	s.Put(col, "b.vcf", card)
	c, _ := newClient(t, s.URL, "p")
	list, err := c.List(context.Background(), col)
	if err != nil || len(list) != 2 || list[0].ETag == "" {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, failMulti := range []bool{false, true} {
		s.FailMulti = failMulti
		res, err := c.Fetch(context.Background(), dav.KindAddressBook, col, []string{col + "a.vcf", col + "b.vcf", col + "gone.vcf"})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Objects) != 2 || string(res.Objects[0].Data) != card || len(res.NotFound) != 1 || len(res.Failed) != 0 {
			t.Fatalf("failMulti=%v: %+v", failMulti, res)
		}
	}
}

func TestLimitsAndOrigin(t *testing.T) {
	big := strings.Repeat("x", 2048)
	var redirectTo string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = io.WriteString(w, big)
		case "/deep/":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:">`+strings.Repeat("<a>", 100)+strings.Repeat("</a>", 100)+`</D:multistatus>`)
		case "/dtd/":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a "aaaa">]><D:multistatus xmlns:D="DAV:"/>`)
		case "/redirect/":
			http.Redirect(w, r, redirectTo, http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	c, err := dav.New(dav.Options{BaseURL: srv.URL, Username: "u", Password: "p", MaxResourceBytes: 1024, MaxResponseBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Fetch(context.Background(), dav.KindCalendar, "/", []string{"/big"})
	if err == nil && len(res.Failed) != 1 {
		t.Fatalf("oversized resource must fail: %+v %v", res, err)
	}
	if _, err := c.List(context.Background(), "/deep/"); err == nil || !strings.Contains(err.Error(), "too deep") {
		t.Fatalf("want depth error, got %v", err)
	}
	if _, err := c.List(context.Background(), "/dtd/"); err == nil {
		t.Fatal("want DTD error")
	}
	redirectTo = "http://evil.example/steal"
	if _, err := c.List(context.Background(), "/redirect/"); err == nil || !strings.Contains(err.Error(), "other origin") {
		t.Fatalf("want origin error, got %v", err)
	}
	if _, err := c.List(context.Background(), "https://evil.example/x/"); err == nil {
		t.Fatal("absolute foreign href must be refused")
	}
	for _, u := range []string{"ftp://x", "https://user:pw@host/", "/relative"} {
		if _, err := dav.New(dav.Options{BaseURL: u}); err == nil || strings.Contains(err.Error(), "pw") {
			t.Errorf("%s: want error without secret, got %v", u, err)
		}
	}
}

func TestRestoreCRLFViaMultiget(t *testing.T) {
	// A server that sends literal CRLF inside XML: the parser yields LF, the
	// client must restore CRLF so the bytes match a GET.
	body := "<?xml version=\"1.0\"?>\r\n<D:multistatus xmlns:D=\"DAV:\" xmlns:C=\"urn:ietf:params:xml:ns:caldav\"><D:response><D:href>/c/a.ics</D:href><D:propstat><D:prop><D:getetag>\"1\"</D:getetag><C:calendar-data>BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c, _ := newClient(t, srv.URL, "p")
	res, err := c.Fetch(context.Background(), dav.KindCalendar, "/c/", []string{"/c/a.ics"})
	if err != nil || len(res.Objects) != 1 || string(res.Objects[0].Data) != "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n" {
		t.Fatalf("got %+v %v", res, err)
	}
}
