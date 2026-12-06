// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func TestTimestampHelpers(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Location: loc})
	ts := time.Date(2026, 12, 4, 21, 18, 0, 0, time.UTC)
	cases := []struct{ lang, want string }{
		{"en", `<time datetime="2026-12-04T22:18:00+01:00" title="2026-12-04T22:18:00+01:00">2026-12-04 22:18 CET</time>`},
		{"de", `<time datetime="2026-12-04T22:18:00+01:00" title="2026-12-04T22:18:00+01:00">04.12.2026, 22:18 CET</time>`},
	}
	for _, c := range cases {
		p := &Page{Lang: c.lang, s: s}
		if got := string(p.Time(ts)); got != c.want {
			t.Errorf("%s: got %s", c.lang, got)
		}
		if got := string(p.Time(&ts)); got != c.want {
			t.Errorf("%s ptr: got %s", c.lang, got)
		}
	}
	de := &Page{Lang: "de", s: s}
	if got := de.TimeText(ts); got != "04.12.2026, 22:18 CET" {
		t.Errorf("TimeText: %s", got)
	}
	if got := string(de.Date(&time.Time{})); !strings.Contains(got, `aria-label="keine"`) || !strings.Contains(got, "—") {
		t.Errorf("empty date: %s", got)
	}
	var nilT *time.Time
	if got := string((&Page{Lang: "en", s: s}).Time(nilT)); !strings.Contains(got, `aria-label="none"`) {
		t.Errorf("nil time: %s", got)
	}
	allDay := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	if got := string(de.Date(&allDay)); got != "24.12.2026" {
		t.Errorf("all-day date shifted: %s", got)
	}
}

func TestActorAndKindLabels(t *testing.T) {
	s := newTestServer(t, Options{})
	de := &Page{Lang: "de", s: s}
	for in, want := range map[string]string{"user:1:admin": "admin", "cli": "CLI", "scheduler": "System", "restore": "System"} {
		if got := de.ActorLabel(in); got != want {
			t.Errorf("ActorLabel(%q) = %q, want %q", in, got, want)
		}
	}
	if got := de.KindCounts(map[string]int{"event": 3, "todo": 1}); got != "3 Termine, 1 Aufgabe" {
		t.Errorf("de: %q", got)
	}
	if got := (&Page{Lang: "en", s: s}).KindCounts(map[string]int{"event": 4}); got != "4 events" {
		t.Errorf("en: %q", got)
	}
}

func TestMarkupInvariants(t *testing.T) {
	s := newTestServer(t, Options{})
	admin := &store.User{ID: 1, Username: "admin", Role: "admin", TOTPEnabled: true}
	for name, body := range renderAll(t, s, admin) {
		if lang := name[strings.LastIndex(name, "/")+1:]; !strings.Contains(body, `<html lang="`+lang+`">`) {
			t.Errorf("%s: html lang does not match the active language", name)
		}
		wrapper := `class="table-wrap" role="region" tabindex="0" aria-label="`
		if n, w := strings.Count(body, "<table"), strings.Count(body, wrapper); n != w {
			t.Errorf("%s: %d tables but %d scrollable labeled wrappers", name, n, w)
		}
	}
}
