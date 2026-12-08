// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"strings"
	"testing"
	"time"
)

func cal(body string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" + strings.ReplaceAll(strings.TrimSpace(body), "\n", "\r\n") + "\r\nEND:VCALENDAR\r\n")
}

func utc(y int, m time.Month, d, h, mi int) time.Time {
	return time.Date(y, m, d, h, mi, 0, 0, time.UTC)
}

func starts(f Fields) []time.Time {
	var out []time.Time
	for _, s := range f.Occur {
		if !s.Open {
			out = append(out, s.Start)
		}
	}
	return out
}

func eqTimes(t *testing.T, got, want []time.Time) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d occurrences %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range got {
		if !got[i].Equal(want[i]) {
			t.Fatalf("occurrence %d: got %v want %v (all: %v)", i, got[i], want[i], got)
		}
	}
}

// Outlook/Exchange write Windows zone names with their own VTIMEZONE (rules
// from 1601). The custom definition is evaluated: DST changes on the last
// Sunday of March/October.
const outlookTZ = `BEGIN:VTIMEZONE
TZID:W. Europe Standard Time
BEGIN:STANDARD
DTSTART:16010101T030000
TZOFFSETFROM:+0200
TZOFFSETTO:+0100
RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=10
END:STANDARD
BEGIN:DAYLIGHT
DTSTART:16010101T020000
TZOFFSETFROM:+0100
TZOFFSETTO:+0200
RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=3
END:DAYLIGHT
END:VTIMEZONE`

func TestOutlookWindowsZoneWithVTimezone(t *testing.T) {
	f := Parse(cal(outlookTZ + `
BEGIN:VEVENT
UID:040000008200E00074C5B7101A82E008
SUMMARY:Jour fixe
DTSTART;TZID=W. Europe Standard Time:20270318T090000
DTEND;TZID=W. Europe Standard Time:20270318T100000
RRULE:FREQ=WEEKLY;BYDAY=TH;COUNT=3
END:VEVENT`))
	// 2027-03-28 is the last Sunday of March: 09:00 CET = 08:00Z, then 09:00 CEST = 07:00Z.
	eqTimes(t, starts(f), []time.Time{utc(2027, 3, 18, 8, 0), utc(2027, 3, 25, 8, 0), utc(2027, 4, 1, 7, 0)})
	if !f.Occur[0].End.Equal(utc(2027, 3, 18, 9, 0)) {
		t.Fatalf("end %v", f.Occur[0].End)
	}
}

// "Customized Time Zone" is not an IANA or Windows name: only the item's
// VTIMEZONE knows it (here a fixed +05:30 plus a fictitious DST rule).
func TestCustomVTimezone(t *testing.T) {
	f := Parse(cal(`BEGIN:VTIMEZONE
TZID:Customized Time Zone
BEGIN:STANDARD
DTSTART:20000101T000000
TZOFFSETFROM:+0630
TZOFFSETTO:+0530
RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=1SU
END:STANDARD
BEGIN:DAYLIGHT
DTSTART:20000101T000000
TZOFFSETFROM:+0530
TZOFFSETTO:+0630
RRULE:FREQ=YEARLY;BYMONTH=4;BYDAY=1SU
END:DAYLIGHT
END:VTIMEZONE
BEGIN:VEVENT
UID:c1
DTSTART;TZID=Customized Time Zone:20270101T120000
DTEND;TZID=Customized Time Zone:20270101T130000
RDATE;TZID=Customized Time Zone:20270601T120000
END:VEVENT`))
	if f.Start == nil || !f.Start.Equal(utc(2027, 1, 1, 6, 30)) {
		t.Fatalf("start %v", f.Start)
	}
	eqTimes(t, starts(f), []time.Time{utc(2027, 1, 1, 6, 30), utc(2027, 6, 1, 5, 30)})
}

// Mozilla style TZIDs carry an IANA name at the end.
func TestMozillaTZID(t *testing.T) {
	f := Parse(cal("BEGIN:VEVENT\nUID:m\nDTSTART;TZID=/mozilla.org/20050126_1/Europe/Berlin:20270701T100000\nEND:VEVENT"))
	if f.Start == nil || !f.Start.Equal(utc(2027, 7, 1, 8, 0)) {
		t.Fatalf("start %v", f.Start)
	}
}

func TestRecurrenceExdateRdateOverride(t *testing.T) {
	f := Parse(cal(`BEGIN:VEVENT
UID:s1
DTSTART;TZID=Europe/Berlin:20270104T100000
DURATION:PT30M
RRULE:FREQ=WEEKLY;BYDAY=MO,WE;UNTIL=20270120T235959Z
EXDATE;TZID=Europe/Berlin:20270111T100000
RDATE;VALUE=DATE-TIME:20270122T150000Z
END:VEVENT
BEGIN:VEVENT
UID:s1
RECURRENCE-ID;TZID=Europe/Berlin:20270113T100000
DTSTART;TZID=Europe/Berlin:20270114T160000
DTEND;TZID=Europe/Berlin:20270114T170000
END:VEVENT`))
	// Mon 4, Wed 6, (Mon 11 excluded), Wed 13 moved to Thu 14 16:00, Mon 18, Wed 20, RDATE 22.
	eqTimes(t, starts(f), []time.Time{utc(2027, 1, 4, 9, 0), utc(2027, 1, 6, 9, 0), utc(2027, 1, 14, 15, 0),
		utc(2027, 1, 18, 9, 0), utc(2027, 1, 20, 9, 0), utc(2027, 1, 22, 15, 0)})
	for _, s := range f.Occur {
		if d := s.End.Sub(s.Start); d != 30*time.Minute && d != time.Hour {
			t.Fatalf("duration %v", d)
		}
	}
}

func TestRuleVariants(t *testing.T) {
	for name, tc := range map[string]struct {
		rule  string
		start string
		want  []time.Time
	}{
		"monthly 2nd tuesday": {"FREQ=MONTHLY;BYDAY=2TU;COUNT=3", "20270112T090000Z",
			[]time.Time{utc(2027, 1, 12, 9, 0), utc(2027, 2, 9, 9, 0), utc(2027, 3, 9, 9, 0)}},
		"last weekday of month": {"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1;COUNT=3", "20270129T090000Z",
			[]time.Time{utc(2027, 1, 29, 9, 0), utc(2027, 2, 26, 9, 0), utc(2027, 3, 31, 9, 0)}},
		"monthly 31st skips short months": {"FREQ=MONTHLY;BYMONTHDAY=31;COUNT=3", "20270131T090000Z",
			[]time.Time{utc(2027, 1, 31, 9, 0), utc(2027, 3, 31, 9, 0), utc(2027, 5, 31, 9, 0)}},
		"yearly feb 29": {"FREQ=YEARLY;COUNT=2", "20280229T090000Z", []time.Time{utc(2028, 2, 29, 9, 0), utc(2032, 2, 29, 9, 0)}},
		"every other day": {"FREQ=DAILY;INTERVAL=2;COUNT=3", "20270101T090000Z",
			[]time.Time{utc(2027, 1, 1, 9, 0), utc(2027, 1, 3, 9, 0), utc(2027, 1, 5, 9, 0)}},
		"yearly thanksgiving": {"FREQ=YEARLY;BYMONTH=11;BYDAY=4TH;COUNT=2", "20271125T170000Z",
			[]time.Time{utc(2027, 11, 25, 17, 0), utc(2028, 11, 23, 17, 0)}},
		"hourly": {"FREQ=HOURLY;INTERVAL=8;COUNT=3", "20270101T000000Z",
			[]time.Time{utc(2027, 1, 1, 0, 0), utc(2027, 1, 1, 8, 0), utc(2027, 1, 1, 16, 0)}},
		"all-day weekly until date": {"FREQ=WEEKLY;UNTIL=20270115", "20270101",
			[]time.Time{utc(2027, 1, 1, 0, 0), utc(2027, 1, 8, 0, 0), utc(2027, 1, 15, 0, 0)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := Parse(cal("BEGIN:VEVENT\nUID:x\nDTSTART:" + tc.start + "\nRRULE:" + tc.rule + "\nEND:VEVENT"))
			eqTimes(t, starts(f), tc.want)
			for _, s := range f.Occur {
				if s.Open {
					t.Fatal("bounded series has an open tail")
				}
			}
		})
	}
}

func TestUnboundedAndUnsupported(t *testing.T) {
	old := nowFunc
	nowFunc = func() time.Time { return utc(2027, 1, 1, 0, 0) }
	defer func() { nowFunc = old }()
	f := Parse(cal("BEGIN:VEVENT\nUID:d\nDTSTART:20270101T090000Z\nDTEND:20270101T093000Z\nRRULE:FREQ=DAILY\nEND:VEVENT"))
	if len(f.Occur) != maxOccur+1 {
		t.Fatalf("%d spans", len(f.Occur))
	}
	tail := f.Occur[len(f.Occur)-1]
	if !tail.Open || !tail.End.IsZero() || !tail.Start.Equal(utc(2027, 1, 1, 9, 0).AddDate(0, 0, maxOccur)) {
		t.Fatalf("tail %+v", tail)
	}
	// Yearly for ever: stops at the 10 year horizon, open after it.
	f = Parse(cal("BEGIN:VEVENT\nUID:y\nDTSTART;VALUE=DATE:20270305\nRRULE:FREQ=YEARLY\nEND:VEVENT"))
	if n := len(starts(f)); n != 11 || !f.Occur[len(f.Occur)-1].Open {
		t.Fatalf("yearly: %d spans", n)
	}
	// Open tail ends at UNTIL when the cap cuts a long bounded series.
	f = Parse(cal("BEGIN:VEVENT\nUID:u\nDTSTART:20270101T090000Z\nRRULE:FREQ=DAILY;UNTIL=20400101T000000Z\nEND:VEVENT"))
	if tail := f.Occur[len(f.Occur)-1]; !tail.Open || !tail.End.Equal(utc(2040, 1, 1, 0, 0)) {
		t.Fatalf("until tail %+v", tail)
	}
	// BYWEEKNO is not supported: one open span from DTSTART (matches every later range).
	f = Parse(cal("BEGIN:VEVENT\nUID:w\nDTSTART:20270101T090000Z\nRRULE:FREQ=YEARLY;BYWEEKNO=20\nEND:VEVENT"))
	if len(f.Occur) != 1 || !f.Occur[0].Open || !f.Occur[0].Start.Equal(utc(2027, 1, 1, 9, 0)) {
		t.Fatalf("unsupported: %+v", f.Occur)
	}
}

func TestDurationAndTodo(t *testing.T) {
	for in, want := range map[string]time.Duration{"PT1H30M": 90 * time.Minute, "P1W": 7 * 24 * time.Hour, "P1DT2H": 26 * time.Hour,
		"-PT5M": -5 * time.Minute, "P": 0, "PT": 0, "P1": 0, "PX": 0} {
		got, ok := parseDuration(in)
		if want == 0 && ok || want != 0 && (!ok || got != want) {
			t.Errorf("%s: %v %v", in, got, ok)
		}
	}
	f := Parse(cal("BEGIN:VTODO\nUID:t\nDUE:20270110T120000Z\nEND:VTODO"))
	if len(f.Occur) != 1 || !f.Occur[0].Start.Equal(utc(2027, 1, 10, 12, 0)) {
		t.Fatalf("todo %+v", f.Occur)
	}
}
