// SPDX-License-Identifier: AGPL-3.0-only

package dav_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
)

func newWriter(t *testing.T, srv *davtest.Server, principal string) *dav.Writer {
	t.Helper()
	c, _ := newClient(t, srv.URL, "p")
	w, err := c.NewWriter(context.Background(), principal)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWriterRequestShapes(t *testing.T) {
	srv := davtest.New("u", "p")
	defer srv.Close()
	srv.AddCollection(&davtest.Collection{Href: "/dav/cal/work/", Kind: "calendar", Name: "Work", Comps: []string{"VEVENT"}})
	srv.Put("/dav/cal/work/", "a.ics", "BEGIN:VCALENDAR\r\nUID:a\r\nEND:VCALENDAR\r\n")
	ctx := context.Background()
	w := newWriter(t, srv, "")
	if got := w.Homes(dav.KindCalendar); !slices.Equal(got, []string{"/dav/cal/"}) {
		t.Fatalf("homes %v", got)
	}

	cal, err := w.CreateCollection(ctx, dav.KindCalendar, "restored-1-abc", dav.CollectionProps{
		DisplayName: `Restored <&> "ü"`, Description: "Restored by x (job #1, i)", Components: []string{"VEVENT", "VTODO"}})
	if err != nil || cal != "/dav/cal/restored-1-abc/" {
		t.Fatalf("mkcalendar: %q %v", cal, err)
	}
	book, err := w.CreateCollection(ctx, dav.KindAddressBook, "restored-2-abc", dav.CollectionProps{DisplayName: "AB", Description: "d"})
	if err != nil || book != "/dav/card/restored-2-abc/" {
		t.Fatalf("mkcol: %q %v", book, err)
	}
	if _, err := w.CreateCollection(ctx, dav.KindCalendar, "restored-1-abc", dav.CollectionProps{DisplayName: "x"}); !errors.Is(err, dav.ErrCollectionExists) {
		t.Fatalf("existing collection: %v", err)
	}
	for _, bad := range []string{"../x", "a/b", "Work", "", "x?y", strings.Repeat("a", 81)} {
		if _, err := w.CreateCollection(ctx, dav.KindCalendar, bad, dav.CollectionProps{DisplayName: "x"}); err == nil {
			t.Fatalf("segment %q accepted", bad)
		}
	}
	c := srv.Collection("/dav/cal/restored-1-abc/")
	if c == nil || c.Name != `Restored <&> "ü"` || c.Desc != "Restored by x (job #1, i)" || !slices.Equal(c.Comps, []string{"VEVENT", "VTODO"}) {
		t.Fatalf("created calendar %+v", c)
	}

	ev := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:e1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := w.Put(ctx, cal, "e1 ü.ics", []byte(ev)); err != nil {
		t.Fatal(err)
	}
	var we *dav.WriteError
	if _, err := w.Put(ctx, cal, "e1 ü.ics", []byte(ev)); !errors.As(err, &we) || we.Code != 412 {
		t.Fatalf("second PUT must be refused by If-None-Match: %v", err)
	}
	if _, err := w.Put(ctx, cal, "other.ics", []byte(ev)); !dav.UIDConflict(err) {
		t.Fatalf("uid conflict not detected: %v", err)
	}
	if _, err := w.Put(ctx, book, "c.vcf", []byte("BEGIN:VCARD\r\nUID:c\r\nEND:VCARD\r\n")); err != nil {
		t.Fatal(err)
	}
	// Existing collections and bad names are refused before any request.
	before := len(srv.WriteLog())
	for _, x := range []struct{ col, name string }{{"/dav/cal/work/", "n.ics"}, {cal, "../a.ics"}, {cal, "a/b.ics"}, {cal, ".."}} {
		if _, err := w.Put(ctx, x.col, x.name, []byte(ev)); err == nil {
			t.Fatalf("put %v accepted", x)
		}
	}
	if len(srv.WriteLog()) != before {
		t.Fatal("refused writes reached the server")
	}
	if got := srv.Get("/dav/cal/work/", "a.ics"); !strings.Contains(got, "UID:a") || len(srv.Members("/dav/cal/work/")) != 1 {
		t.Fatal("existing collection modified")
	}

	// Exact request shapes: only MKCALENDAR, MKCOL and conditional PUT.
	for _, x := range srv.WriteLog() {
		switch x.Method {
		case "MKCALENDAR":
			if !strings.Contains(x.Body, `<C:mkcalendar xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`) ||
				!strings.Contains(x.Body, `<D:displayname>Restored &lt;&amp;&gt; &#34;ü&#34;</D:displayname>`) ||
				!strings.Contains(x.Body, `<C:supported-calendar-component-set><C:comp name="VEVENT"/><C:comp name="VTODO"/></C:supported-calendar-component-set>`) ||
				!strings.Contains(x.Body, `<C:calendar-description>Restored by x (job #1, i)</C:calendar-description>`) {
				if !strings.Contains(x.Body, "<D:displayname>x</D:displayname>") {
					t.Fatalf("MKCALENDAR body %s", x.Body)
				}
			}
		case "MKCOL":
			if !strings.Contains(x.Body, `<D:resourcetype><D:collection/><R:addressbook/></D:resourcetype>`) ||
				!strings.Contains(x.Body, `<R:addressbook-description>d</R:addressbook-description>`) {
				t.Fatalf("MKCOL body %s", x.Body)
			}
		case "PUT":
			ct := x.Header.Get("Content-Type")
			if x.Header.Get("If-None-Match") != "*" || (ct != "text/calendar; charset=utf-8" && ct != "text/vcard; charset=utf-8") {
				t.Fatalf("PUT headers %v", x.Header)
			}
			if strings.HasPrefix(x.Path, "/dav/card/") != (ct == "text/vcard; charset=utf-8") {
				t.Fatalf("content type %s for %s", ct, x.Path)
			}
		default:
			t.Fatalf("unexpected write method %s %s", x.Method, x.Path)
		}
	}
	if !slices.ContainsFunc(srv.WriteLog(), func(x davtest.Write) bool {
		return x.Path == "/dav/cal/restored-1-abc/e1%20%C3%BC.ics" || x.Path == "/dav/cal/restored-1-abc/e1 ü.ics"
	}) {
		t.Fatal("escaped resource name not used")
	}

	// Adopt only with the marker in the description.
	w2 := newWriter(t, srv, "")
	if _, err := w2.Adopt(ctx, dav.KindCalendar, "restored-1-abc", "(job #2, i)"); !errors.Is(err, dav.ErrCollectionExists) {
		t.Fatalf("foreign marker adopted: %v", err)
	}
	if _, err := w2.Put(ctx, cal, "z.ics", []byte(ev)); err == nil {
		t.Fatal("w2 wrote into a collection it did not create or adopt")
	}
	if h, err := w2.Adopt(ctx, dav.KindCalendar, "restored-1-abc", "(job #1, i)"); err != nil || h != cal {
		t.Fatalf("adopt: %q %v", h, err)
	}
}

func TestWriterSOGoAndPrivileges(t *testing.T) {
	srv := davtest.New("u", "p")
	defer srv.Close()
	srv.SOGo = true
	ctx := context.Background()
	w := newWriter(t, srv, "/SOGo/dav/alice@example.com/")
	cal, err := w.CreateCollection(ctx, dav.KindCalendar, "r-1", dav.CollectionProps{DisplayName: "R"})
	if err != nil {
		t.Fatal(err)
	}
	ev := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:e1\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := w.Put(ctx, cal, "a.ics", []byte(ev)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Put(ctx, cal, "b.ics", []byte(ev)); !dav.UIDConflict(err) {
		t.Fatalf("SOGo 409 UID conflict not detected: %v", err)
	}
	// A fresh writer (resumed job) reclaims only the recorded href below the home.
	w2 := newWriter(t, srv, "/SOGo/dav/alice@example.com/")
	if err := w2.Reclaim(dav.KindCalendar, "r-1", "/dav/cal/other/"); err == nil {
		t.Fatal("reclaimed a foreign href")
	}
	if err := w2.Reclaim(dav.KindCalendar, "r-1", cal); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.Put(ctx, cal, "c.ics", []byte(strings.Replace(ev, "e1", "e2", 1))); err != nil {
		t.Fatal(err)
	}
	c, _ := newClient(t, srv.URL, "p")
	if p, err := c.Privileges(ctx, "/dav/cal/"); err != nil || !slices.Contains(p, "bind") {
		t.Fatalf("privileges %v %v", p, err)
	}
	srv.ReadOnly = true
	if p, _ := c.Privileges(ctx, "/dav/cal/"); !slices.Equal(p, []string{"read"}) {
		t.Fatalf("read-only privileges %v", p)
	}
	var we *dav.WriteError
	if _, err := w.CreateCollection(ctx, dav.KindCalendar, "r-2", dav.CollectionProps{DisplayName: "R"}); !errors.As(err, &we) || we.Code != 403 {
		t.Fatalf("read-only mkcalendar: %v", err)
	}
}
