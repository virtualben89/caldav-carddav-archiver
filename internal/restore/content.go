// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"crypto/rand"
	"fmt"
	"strings"
	"unicode/utf8"
)

// line is one logical content line with the physical text it came from.
type line struct {
	raw  string // original physical lines incl. line breaks
	text string // unfolded, without line break
}

// splitLines unfolds iCalendar/vCard content lines (RFC 5545 §3.1) but keeps
// the original text, so unchanged lines are written back byte for byte.
// raw is a substring of s (continuations extend it); text is built once per
// logical line, so many continuation lines stay linear.
func splitLines(s string) []line {
	var out []line
	var text strings.Builder
	start, end := 0, 0 // raw span of the current logical line
	flush := func() {
		if end > start {
			out = append(out, line{raw: s[start:end], text: text.String()})
		}
		text.Reset()
		start = end
	}
	for end < len(s) {
		i := strings.IndexByte(s[end:], '\n')
		phys := s[end:]
		if i >= 0 {
			phys = s[end : end+i+1]
		}
		content := strings.TrimRight(phys, "\r\n")
		if end > start && (strings.HasPrefix(phys, " ") || strings.HasPrefix(phys, "\t")) {
			text.WriteString(content[1:])
		} else {
			flush()
			text.WriteString(content)
		}
		end += len(phys)
	}
	flush()
	return out
}

// parsed splits "NAME;P=V;P2="a;b":value" outside quotes.
type parsed struct {
	name   string
	params []string
	value  string
}

func parseLine(t string) (parsed, bool) {
	var p parsed
	quoted, start := false, 0
	var parts []string
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case c == '"':
			quoted = !quoted
		case !quoted && c == ';':
			parts = append(parts, t[start:i])
			start = i + 1
		case !quoted && c == ':':
			parts = append(parts, t[start:i])
			p.name, p.params, p.value = strings.ToUpper(parts[0]), parts[1:], t[i+1:]
			return p, true
		}
	}
	return p, false
}

func (p parsed) String() string {
	var b strings.Builder
	b.WriteString(p.name)
	for _, x := range p.params {
		b.WriteString(";" + x)
	}
	b.WriteString(":" + p.value)
	return b.String()
}

// fold writes t folded at 75 octets (on UTF-8 boundaries) with eol.
func fold(t, eol string) string {
	var b strings.Builder
	first := true
	for len(t) > 0 {
		limit := 75
		if !first {
			limit = 74 // the leading space counts
			b.WriteByte(' ')
		}
		n := min(limit, len(t))
		for n < len(t) && n > 0 && !utf8.RuneStart(t[n]) {
			n--
		}
		if n == 0 { // invalid UTF-8 without a rune start in reach: cut anyway (else no progress)
			n = min(limit, len(t))
		}
		if n < len(t) && n > 1 && t[n-1] == '\r' { // a bare CR before the break would become CRLF
			n--
		}
		b.WriteString(t[:n] + eol)
		t, first = t[n:], false
	}
	return b.String()
}

func eolOf(s string) string {
	if strings.Contains(s, "\r\n") || !strings.Contains(s, "\n") {
		return "\r\n"
	}
	return "\n"
}

// transform walks the lines with a component stack; edit returns the new
// text of a line (ok=true) or drop=true to remove it.
func transform(raw string, edit func(stack []string, p parsed) (text string, drop, ok bool)) (string, int) {
	eol := eolOf(raw)
	var b strings.Builder
	var stack []string
	changed := 0
	for _, l := range splitLines(raw) {
		p, valid := parseLine(l.text)
		if valid {
			switch p.name {
			case "BEGIN":
				stack = append(stack, strings.ToUpper(strings.TrimSpace(p.value)))
				b.WriteString(l.raw)
				continue
			case "END":
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				b.WriteString(l.raw)
				continue
			}
			if text, drop, ok := edit(stack, p); ok || drop {
				changed++
				if !drop {
					b.WriteString(fold(text, eol))
				}
				continue
			}
		}
		b.WriteString(l.raw)
	}
	return b.String(), changed
}

// uidComponents are the components whose UID identifies the item; all
// overrides (RECURRENCE-ID instances) share it. VALARM UIDs stay untouched.
var uidComponents = map[string]bool{"VEVENT": true, "VTODO": true, "VJOURNAL": true, "VFREEBUSY": true}

// RewriteUID replaces the item UID oldUID with newUID in every top-level
// component of an iCalendar object (incl. recurrence overrides) or in a
// vCard. It returns the data and whether a UID was replaced.
func RewriteUID(raw, oldUID, newUID string) (string, bool) {
	out, n := transform(raw, func(stack []string, p parsed) (string, bool, bool) {
		if p.name != "UID" || p.value != oldUID {
			return "", false, false
		}
		top := (len(stack) == 2 && stack[0] == "VCALENDAR" && uidComponents[stack[1]]) || (len(stack) == 1 && stack[0] == "VCARD")
		if !top {
			return "", false, false
		}
		p.value = newUID
		return p.String(), false, true
	})
	return out, n > 0
}

// schedParams are removed from ORGANIZER/ATTENDEE before SCHEDULE-AGENT=CLIENT is set.
var schedParams = []string{"SCHEDULE-AGENT", "SCHEDULE-STATUS", "SCHEDULE-FORCE-SEND"}

// StripScheduling makes the server treat an object as client-scheduled
// (RFC 6638 §7.1 SCHEDULE-AGENT=CLIENT on every ORGANIZER and ATTENDEE of
// the scheduling components), drops SCHEDULE-STATUS / SCHEDULE-FORCE-SEND
// and the iTIP METHOD property. Organizer and attendees are kept as data.
// ATTENDEEs of VALARM (e-mail alarm recipients) are left alone.
func StripScheduling(raw string) string {
	out, _ := transform(raw, func(stack []string, p parsed) (string, bool, bool) {
		if p.name == "METHOD" && len(stack) == 1 && stack[0] == "VCALENDAR" {
			return "", true, false
		}
		if (p.name != "ORGANIZER" && p.name != "ATTENDEE") || len(stack) != 2 || stack[0] != "VCALENDAR" || !uidComponents[stack[1]] {
			return "", false, false
		}
		var keep []string
		for _, x := range p.params {
			name, _, _ := strings.Cut(x, "=")
			drop := false
			for _, s := range schedParams {
				drop = drop || strings.EqualFold(strings.TrimSpace(name), s)
			}
			if !drop {
				keep = append(keep, x)
			}
		}
		p.params = append(keep, "SCHEDULE-AGENT=CLIENT")
		return p.String(), false, true
	})
	return out
}

// DetachOrganizer renames ORGANIZER to X-ARCHIVER-ORGANIZER (value and
// parameters kept). SOGo 5.12 ignores SCHEDULE-AGENT=CLIENT and still
// writes the event into internal attendees' calendars (overwriting their
// copy with the same UID); without an ORGANIZER it schedules nothing.
func DetachOrganizer(raw string) string {
	out, _ := transform(raw, func(stack []string, p parsed) (string, bool, bool) {
		if p.name != "ORGANIZER" || len(stack) != 2 || stack[0] != "VCALENDAR" || !uidComponents[stack[1]] {
			return "", false, false
		}
		p.name = "X-ARCHIVER-ORGANIZER"
		return p.String(), false, true
	})
	return out
}

// HasScheduling reports whether an iCalendar object has an ORGANIZER or ATTENDEE
// (preview: how many items scheduling stripping affects).
func HasScheduling(raw string) bool {
	found := false
	transform(raw, func(stack []string, p parsed) (string, bool, bool) {
		found = found || ((p.name == "ORGANIZER" || p.name == "ATTENDEE") && len(stack) == 2 && uidComponents[stack[1]])
		return "", false, false
	})
	return found
}

// NewUID returns a random UUID (version 4).
func NewUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
