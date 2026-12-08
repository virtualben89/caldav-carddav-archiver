// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

const recurring = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\nMETHOD:REQUEST\r\n" +
	"BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nUID:series-1\r\nDTSTART:20261201T090000Z\r\nRRULE:FREQ=DAILY;COUNT=5\r\nSUMMARY:Daily\r\n" +
	"ORGANIZER;CN=\"Doe; John: Boss\";SCHEDULE-STATUS=1.2:mailto:boss@example.com\r\n" +
	"ATTENDEE;SCHEDULE-AGENT=SERVER;PARTSTAT=ACCEPTED;CN=A very long name that makes this line exceed seventy-five octets:mailto:a@example.com\r\n" +
	"BEGIN:VALARM\r\nUID:alarm-uid\r\nACTION:EMAIL\r\nATTENDEE:mailto:me@example.com\r\nEND:VALARM\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUI\r\n D:series-1\r\nRECURRENCE-ID:20261203T090000Z\r\nDTSTART:20261203T100000Z\r\nSUMMARY:Moved\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestRewriteUIDRecurrence(t *testing.T) {
	out, ok := RewriteUID(recurring, "series-1", "new-uid")
	if !ok {
		t.Fatal("not rewritten")
	}
	if n := strings.Count(out, "UID:new-uid\r\n"); n != 2 { // master + folded override
		t.Fatalf("want 2 rewritten UIDs, got %d:\n%s", n, out)
	}
	if strings.Contains(out, "series-1") || !strings.Contains(out, "UID:alarm-uid\r\n") {
		t.Fatalf("old UID left or VALARM UID changed:\n%s", out)
	}
	// Everything else is byte-identical.
	if strings.ReplaceAll(out, "UID:new-uid\r\n", "") != strings.ReplaceAll(strings.ReplaceAll(recurring, "UID:series-1\r\n", ""), "UI\r\n D:series-1\r\n", "") {
		t.Fatalf("other lines changed:\n%s", out)
	}
	if _, ok := RewriteUID(recurring, "other", "x"); ok {
		t.Fatal("rewrote a non-matching UID")
	}
	vc := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:urn:uuid:1\r\nFN:A\r\nEND:VCARD\r\n"
	if out, ok := RewriteUID(vc, "urn:uuid:1", "urn:uuid:2"); !ok || out != strings.Replace(vc, "uuid:1", "uuid:2", 1) {
		t.Fatalf("vcard: %q", out)
	}
	lf := "BEGIN:VCARD\nUID:a\nEND:VCARD\n" // LF input keeps LF
	if out, _ := RewriteUID(lf, "a", "b"); out != "BEGIN:VCARD\nUID:b\nEND:VCARD\n" {
		t.Fatalf("lf: %q", out)
	}
}

func TestStripScheduling(t *testing.T) {
	out := StripScheduling(recurring)
	if strings.Contains(out, "METHOD:") || strings.Contains(out, "SCHEDULE-STATUS") || strings.Contains(out, "SCHEDULE-AGENT=SERVER") {
		t.Fatalf("scheduling left:\n%s", out)
	}
	unfolded := strings.ReplaceAll(out, "\r\n ", "")
	if !strings.Contains(unfolded, "ORGANIZER;CN=\"Doe; John: Boss\";SCHEDULE-AGENT=CLIENT:mailto:boss@example.com\r\n") {
		t.Fatalf("organizer:\n%s", unfolded)
	}
	if !strings.Contains(unfolded, "ATTENDEE;PARTSTAT=ACCEPTED;CN=A very long name that makes this line exceed seventy-five octets;SCHEDULE-AGENT=CLIENT:mailto:a@example.com\r\n") {
		t.Fatalf("attendee:\n%s", unfolded)
	}
	if !strings.Contains(out, "ATTENDEE:mailto:me@example.com\r\n") { // VALARM recipient untouched
		t.Fatalf("valarm attendee changed:\n%s", out)
	}
	for _, l := range strings.Split(out, "\r\n") {
		if len(l) > 75 {
			t.Fatalf("line not folded: %q", l)
		}
	}
	if !HasScheduling(recurring) || HasScheduling("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n") {
		t.Fatal("HasScheduling")
	}
	if StripScheduling(StripScheduling(recurring)) != out {
		t.Fatal("not idempotent")
	}
}

func TestDetachOrganizer(t *testing.T) {
	out := strings.ReplaceAll(DetachOrganizer(StripScheduling(recurring)), "\r\n ", "")
	if strings.Contains(out, "\nORGANIZER") || !strings.Contains(out, "\r\nX-ARCHIVER-ORGANIZER;CN=\"Doe; John: Boss\";SCHEDULE-AGENT=CLIENT:mailto:boss@example.com\r\n") {
		t.Fatalf("organizer:\n%s", out)
	}
	if !strings.Contains(out, "ATTENDEE;PARTSTAT=ACCEPTED;") || !strings.Contains(out, "ATTENDEE:mailto:me@example.com\r\n") {
		t.Fatalf("attendees changed:\n%s", out)
	}
}

func TestFoldUTF8(t *testing.T) {
	s := "SUMMARY:" + strings.Repeat("ü", 60)
	f := fold(s, "\r\n")
	for _, l := range strings.Split(strings.TrimSuffix(f, "\r\n"), "\r\n") {
		if len(l) > 75 || !strings.HasPrefix(l, "S") && !strings.HasPrefix(l, " ") {
			t.Fatalf("bad fold %q", l)
		}
	}
	if strings.ReplaceAll(strings.TrimSuffix(f, "\r\n"), "\r\n ", "") != s {
		t.Fatal("fold changed content")
	}
}

func TestSegmentAndNames(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
	for _, n := range []string{"Restored-2026-12-06 1012 Kalender ü", "../../etc/passwd", "\u202eevil", "", "日本語", strings.Repeat("x", 300)} {
		s := Segment(n)
		if !re.MatchString(s) || strings.Contains(s, "..") {
			t.Fatalf("Segment(%q) = %q", n, s)
		}
	}
	if a, b := Segment("Same"), Segment("Same"); a == b {
		t.Fatal("segments must be unique")
	}
	if !strings.HasPrefix(Segment("Restored-2026-12-06 1012 Work"), "restored-2026-12-06-1012-work-") {
		t.Fatal(Segment("Restored-2026-12-06 1012 Work"))
	}
	for n, ok := range map[string]bool{"Kalender (alt) ü": true, "": false, "a\nb": false, "a\u202eb": false, strings.Repeat("x", 201): false} {
		if validDisplayName(n) != ok {
			t.Fatalf("validDisplayName(%q) != %v", n, ok)
		}
	}
	e := New(nil, nil, nil, Options{Location: time.FixedZone("CET", 3600)})
	if got := e.DefaultName("Work", time.Date(2026, 12, 6, 9, 12, 0, 0, time.UTC)); got != "Restored-2026-12-06 10-12 Work" {
		t.Fatal(got)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(NewUID()) {
		t.Fatal(NewUID())
	}
}
