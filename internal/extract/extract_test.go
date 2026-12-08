// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const event = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//EN\r\n" +
	"BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nUID:ev-1@example.com\r\nDTSTAMP:20261201T100000Z\r\n" +
	"DTSTART;TZID=Europe/Berlin:20261210T090000\r\nDTEND;TZID=Europe/Berlin:20261210T100000\r\n" +
	"SUMMARY:Team meeting\\, weekly\r\nDESCRIPTION:Line one\\nLine two with a very long text that is fol\r\n ded here\r\n" +
	"LOCATION:Room \"A\"\r\nRRULE:FREQ=WEEKLY;BYDAY=TH\r\nSTATUS:confirmed\r\n" +
	"ORGANIZER;CN=\"Boss: Big\":mailto:boss@example.com\r\n" +
	"ATTENDEE;CN=A;PARTSTAT=ACCEPTED:mailto:a@example.com\r\nATTENDEE:MAILTO:b@example.com\r\n" +
	"CATEGORIES:Work,Weekly\\,ish\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:alarm text\r\nTRIGGER:-PT15M\r\nEND:VALARM\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:ev-1@example.com\r\nRECURRENCE-ID:20261217T090000Z\r\nSUMMARY:Override\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func TestEvent(t *testing.T) {
	f := Parse([]byte(event))
	berlin, _ := time.LoadLocation("Europe/Berlin")
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, berlin).UTC()
	want := Fields{
		Kind: "event", UID: "ev-1@example.com", Summary: "Team meeting, weekly",
		Description: "Line one\nLine two with a very long text that is folded here",
		Location:    `Room "A"`, Start: &start, Status: "CONFIRMED", RRule: "FREQ=WEEKLY;BYDAY=TH",
		Organizer: "boss@example.com", Attendees: []string{"a@example.com", "b@example.com"},
		Categories: []string{"Work", "Weekly,ish"},
	}
	end := start.Add(time.Hour)
	want.End = &end
	if len(f.Occur) < 100 || !f.Occur[0].Start.Equal(start) { // weekly, unbounded: occurrence tests in occur_test.go
		t.Fatalf("occurrences: %d", len(f.Occur))
	}
	f.Occur = nil
	if !reflect.DeepEqual(f, want) {
		t.Fatalf("got  %+v\nwant %+v", f, want)
	}
}

func TestTodoDates(t *testing.T) {
	f := Parse([]byte("BEGIN:VCALENDAR\nBEGIN:VTODO\nUID:t1\nSUMMARY:Buy milk\nDUE;VALUE=DATE:20261224\nDTSTART:20261201T080000Z\nEND:VTODO\nEND:VCALENDAR\n"))
	if f.Kind != "todo" || f.Summary != "Buy milk" || f.UID != "t1" {
		t.Fatalf("got %+v", f)
	}
	if f.Due == nil || !f.Due.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("due: %v", f.Due)
	}
	if f.Start == nil || !f.Start.Equal(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("start: %v", f.Start)
	}
}

func TestUnknownTZIDFallsBackToUTC(t *testing.T) {
	f := Parse([]byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nDTSTART;TZID=Nowhere Standard Time:20261210T090000\nEND:VEVENT\nEND:VCALENDAR\n"))
	if f.Start == nil || !f.Start.Equal(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("start: %v", f.Start)
	}
	// A Windows zone name without VTIMEZONE maps through CLDR (W. Europe = Europe/Berlin, CET in December).
	f = Parse([]byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nDTSTART;TZID=W. Europe Standard Time:20261210T090000\nEND:VEVENT\nEND:VCALENDAR\n"))
	if f.Start == nil || !f.Start.Equal(time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("windows zone: %v", f.Start)
	}
}

func TestVCard(t *testing.T) {
	card := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c-1\r\nFN:Jörg Müller\r\nN:Müller;Jörg;;;\r\n" +
		"ORG:ACME Inc.;Sales\r\nitem1.EMAIL;TYPE=INTERNET:jm@example.com\r\nEMAIL;TYPE=WORK:j.m@example.org\r\n" +
		"TEL;TYPE=CELL:+49 170 1234567\r\nTEL;VALUE=uri:tel:+49-30-1234\r\nCATEGORIES:Friends,Work\r\nNOTE:Met at\\, conf\r\nEND:VCARD\r\n"
	f := Parse([]byte(card))
	want := Fields{
		Kind: "contact", UID: "c-1", FN: "Jörg Müller", Org: "ACME Inc., Sales",
		Emails: []string{"jm@example.com", "j.m@example.org"}, Phones: []string{"+49 170 1234567", "+49-30-1234"},
		Categories: []string{"Friends", "Work"}, Description: "Met at, conf",
	}
	if !reflect.DeepEqual(f, want) {
		t.Fatalf("got  %+v\nwant %+v", f, want)
	}
}

func TestBrokenInput(t *testing.T) {
	for name, in := range map[string]string{
		"empty":        "",
		"garbage":      "\x00\x01 not ical at all",
		"journal only": "BEGIN:VCALENDAR\nBEGIN:VJOURNAL\nUID:j\nEND:VJOURNAL\nEND:VCALENDAR\n",
		"deep nesting": strings.Repeat("BEGIN:X\n", 100),
		"bad param":    "BEGIN:VCALENDAR\nBEGIN:VEVENT\nSUMMARY;CN=\"unterminated:x\nEND:VEVENT\nEND:VCALENDAR\n",
	} {
		f := Parse([]byte(in))
		if f.Kind != "other" && name != "bad param" {
			t.Errorf("%s: kind %q", name, f.Kind)
		}
	}
	// Unterminated event still yields fields.
	f := Parse([]byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:u\nSUMMARY:cut off"))
	if f.Kind != "event" || f.Summary != "cut off" {
		t.Fatalf("got %+v", f)
	}
}
