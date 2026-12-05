// SPDX-License-Identifier: AGPL-3.0-only

package export

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // file name table, not credentials
		"Work":                "Work",
		"../../etc/passwd":    "_.._etc_passwd",
		"..":                  "_",
		".hidden":             "hidden",
		"a/b\\c":              "a_b_c",
		"Geburtstage Ärzte":   "Geburtstage Ärzte",
		"Renée.ics":           "Renée.ics",
		"x\u202Egnp.exe":      "x_gnp.exe", // RTL override
		"tab\there\x00":       "tab_here_",
		"CON":                 "_CON",
		"Calendar (a@b.de)":   "Calendar (a@b.de)",
		"nul.txt":             "_nul.txt",
		"trailing. ":          "trailing",
		"":                    "_",
		"user@example.com":    "user@example.com",
		"日本語カレンダー":            "日本語カレンダー",
		"a:b*c?d\"e<f>g|h":    "a_b_c_d_e_f_g_h",
		"  spaced  ":          "spaced",
		"%2e%2e":              "_2e_2e",
		"C:\\Windows\\system": "C__Windows_system",
	} {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", in, got, want)
		}
	}
	long := SafeName(strings.Repeat("ä", 100))
	if len(long) > maxNameBytes || !utf8.ValidString(long) {
		t.Fatalf("long name: %d bytes, valid %v", len(long), utf8.ValidString(long))
	}
}

func TestUniqueNames(t *testing.T) {
	n := names{}
	got := []string{n.unique("a", ".ics"), n.unique("A", ".ics"), n.unique("a", ".ics"), n.unique("a", ".vcf"), n.unique("a-2", ".ics")}
	want := []string{"a.ics", "A-2.ics", "a-3.ics", "a.vcf", "a-2-2.ics"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestHrefBase(t *testing.T) {
	for in, want := range map[string]string{"/dav/cal/abc%20def.ics": "abc def.ics", "/dav/cal/": "cal", "": "", "/": ""} {
		if got := hrefBase(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

const tzBerlin = "BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n"

func cal(body string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//x//y//EN\r\nMETHOD:PUBLISH\r\n" + body + "END:VCALENDAR\r\n"
}

func TestCombinedCalendar(t *testing.T) {
	var b strings.Builder
	w := newCalendarWriter(&b)
	ev := func(uid string) string {
		return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART;TZID=Europe/Berlin:20261205T100000\r\nBEGIN:VALARM\r\nACTION:DISPLAY\r\nEND:VALARM\r\nEND:VEVENT\r\n"
	}
	for _, raw := range []string{
		cal(tzBerlin + ev("1")),
		strings.ReplaceAll(cal(ev("2")+tzBerlin), "\r\n", "\n"), // LF-only input, timezone after the event
		cal("BEGIN:VTIMEZONE\r\nTZID:America/New_York\r\nEND:VTIMEZONE\r\n" + "BEGIN:VTODO\r\nUID:3\r\nEND:VTODO\r\n"),
	} {
		if err := w.add(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for sub, n := range map[string]int{
		"BEGIN:VCALENDAR\r\n": 1, "END:VCALENDAR\r\n": 1, "TZID:Europe/Berlin\r\n": 1, "TZID:America/New_York": 1,
		"BEGIN:VEVENT\r\n": 2, "BEGIN:VALARM\r\n": 2, "BEGIN:VTODO\r\n": 1, "METHOD:": 0, "PRODID:": 1,
	} {
		if got := strings.Count(out, sub); got != n {
			t.Errorf("%q: %d, want %d\n%s", sub, got, n, out)
		}
	}
	if strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") || !strings.HasSuffix(out, "END:VCALENDAR\r\n") {
		t.Fatal("not CRLF-terminated")
	}
	// Balanced BEGIN/END.
	if strings.Count(out, "BEGIN:") != strings.Count(out, "END:") {
		t.Fatal("unbalanced components")
	}
}

func TestCRLF(t *testing.T) {
	if got := crlf("a\nb"); got != "a\r\nb\r\n" {
		t.Fatalf("%q", got)
	}
	if got := crlf("a\r\nb\r\n"); got != "a\r\nb\r\n" {
		t.Fatalf("%q", got)
	}
}
