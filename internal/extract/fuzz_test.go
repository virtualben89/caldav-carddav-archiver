// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"testing"
	"time"
	"unicode/utf8"
)

var fuzzSeeds = []string{
	"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:a@b\r\nSUMMARY:Team\\, weekly\r\nDTSTART;TZID=Europe/Berlin:20261201T090000\r\n" +
		"DTEND;TZID=Europe/Berlin:20261201T100000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,WE;COUNT=10\r\nEXDATE;TZID=Europe/Berlin:20261203T090000\r\n" +
		"ORGANIZER;CN=\"A; B\":mailto:a@example.com\r\nATTENDEE:mailto:b@example.com\r\nBEGIN:VALARM\r\nTRIGGER:-PT5M\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
	"BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\nTZID:W. Europe Standard Time\r\nBEGIN:STANDARD\r\nDTSTART:16010101T030000\r\nTZOFFSETFROM:+0200\r\n" +
		"TZOFFSETTO:+0100\r\nRRULE:FREQ=YEARLY;BYDAY=-1SU;BYMONTH=10\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VTODO\r\nUID:t\r\nDUE;VALUE=DATE:20261224\r\n" +
		"SUMMARY:Gifts\r\nEND:VTODO\r\nEND:VCALENDAR\r\n",
	"BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Renée Müller\r\nN:Müller;Renée;;;\r\nEMAIL;TYPE=work:r@example.com\r\nTEL:+49 30 1234\r\nORG:ACME;Dev\r\n" +
		"CATEGORIES:a,b\\,c\r\nEND:VCARD\r\n",
	"BEGIN:VCALENDAR\nBEGIN:VEVENT\nSUMMARY:fold\n ed line\nDTSTART:20260101\nEND:VEVENT\nEND:VCALENDAR\n",
	"BEGIN:VEVENT\r\nEND:VCALENDAR\r\n",
	"BEGIN:X\r\nBEGIN:X\r\nBEGIN:X\r\n",
	":::\r\n;;;\r\n",
	"BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\nTZID:X\r\nBEGIN:STANDARD\r\nDTSTART:00010101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0000\r\n" +
		"RRULE:FREQ=YEARLY;COUNT=999999\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nDTSTART;TZID=X:00010101T000000\r\n" +
		"RRULE:FREQ=YEARLY;BYMONTH=1,2,3;BYSETPOS=1\r\nEXDATE:00020101T000000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
	"BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDTSTART:20270101T000000Z\r\nRRULE:FREQ=MINUTELY;BYMONTH=2;BYMONTHDAY=30\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
}

// FuzzParse feeds arbitrary bytes to the tolerant iCalendar/vCard parser:
// it must never panic and must respect its multi-value caps.
func FuzzParse(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		start := time.Now()
		fl := Parse(raw)
		if d := time.Since(start); d > slowLimit() && len(raw) < 1<<20 {
			t.Fatalf("slow input: %v for %d bytes", d, len(raw)) // the syncer parses every archived object
		}
		switch fl.Kind {
		case "event", "todo", "contact", "other":
		default:
			t.Fatalf("kind %q", fl.Kind)
		}
		for _, l := range [][]string{fl.Attendees, fl.Emails, fl.Phones, fl.Categories} {
			if len(l) > maxValues {
				t.Fatalf("%d values", len(l))
			}
		}
		if utf8.Valid(raw) && !utf8.ValidString(fl.Summary) {
			t.Fatalf("summary not UTF-8: %q", fl.Summary)
		}
	})
}

// slowLimit is the time budget per input. Under the race detector (CI runs
// go test -race with coverage on shared runners) the parser is 5-10x slower,
// and the 2 s budget made the pathological seed #7 flaky there.
func slowLimit() time.Duration {
	if raceEnabled {
		return 15 * time.Second
	}
	return 2 * time.Second
}
