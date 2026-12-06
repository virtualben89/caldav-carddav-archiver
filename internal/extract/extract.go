// SPDX-License-Identifier: AGPL-3.0-only

// Package extract pulls searchable fields out of iCalendar (RFC 5545) and
// vCard (RFC 6350) data. It is deliberately tolerant: broken input yields
// Kind "other" and whatever fields could be read; the raw data is archived
// unchanged by the caller either way.
package extract

import (
	"strings"
	"time"
	_ "time/tzdata" // TZID lookups must work in the distroless image
)

// Limits protecting against hostile input. The caller already caps the size.
const (
	maxDepth  = 16
	maxValues = 1000 // per multi-valued field
)

// Fields holds the extracted data. Empty strings mean "absent".
type Fields struct {
	Kind        string // event, todo, contact, other
	UID         string
	Summary     string
	Description string
	Location    string
	Start       *time.Time
	End         *time.Time
	Due         *time.Time
	Status      string
	RRule       string
	Organizer   string
	Attendees   []string
	FN          string
	Emails      []string
	Phones      []string
	Org         string
	Categories  []string
}

type property struct {
	name   string
	params map[string]string
	value  string
}

// Parse extracts fields from a calendar object resource or a vCard.
func Parse(raw []byte) Fields {
	props, root, ok := mainComponent(string(raw))
	f := Fields{Kind: "other"}
	if !ok {
		return f
	}
	switch root {
	case "VEVENT":
		f.Kind = "event"
		calendarFields(&f, props)
	case "VTODO":
		f.Kind = "todo"
		calendarFields(&f, props)
	case "VCARD":
		f.Kind = "contact"
		cardFields(&f, props)
	}
	return f
}

// mainComponent returns the properties of the first VEVENT/VTODO inside a
// VCALENDAR (VTIMEZONE and nested VALARMs are skipped), or of the VCARD.
func mainComponent(data string) (props []property, name string, ok bool) {
	var stack []string
	capturing := -1 // stack depth of the captured component
	for _, line := range unfold(data) {
		p, valid := parseLine(line)
		if !valid {
			continue
		}
		switch p.name {
		case "BEGIN":
			comp := strings.ToUpper(p.value)
			stack = append(stack, comp)
			if len(stack) > maxDepth {
				return nil, "", false
			}
			if capturing < 0 && name == "" && (comp == "VCARD" && len(stack) == 1 ||
				(comp == "VEVENT" || comp == "VTODO") && len(stack) == 2 && stack[0] == "VCALENDAR") {
				capturing, name = len(stack), comp
			}
			continue
		case "END":
			if len(stack) == 0 {
				return props, name, name != ""
			}
			if len(stack) == capturing {
				return props, name, true
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if capturing > 0 && len(stack) == capturing {
			props = append(props, p)
		}
	}
	// Unterminated: keep what we have.
	return props, name, name != ""
}

func calendarFields(f *Fields, props []property) {
	f.UID = first(props, "UID")
	f.Summary = text(first(props, "SUMMARY"))
	f.Description = text(first(props, "DESCRIPTION"))
	f.Location = text(first(props, "LOCATION"))
	f.Status = strings.ToUpper(first(props, "STATUS"))
	f.RRule = first(props, "RRULE")
	f.Organizer = mailto(first(props, "ORGANIZER"))
	for _, p := range props {
		switch p.name {
		case "DTSTART":
			f.Start = parseTime(p)
		case "DTEND":
			f.End = parseTime(p)
		case "DUE":
			f.Due = parseTime(p)
		case "ATTENDEE":
			f.Attendees = appendCapped(f.Attendees, mailto(p.value))
		case "CATEGORIES":
			for _, c := range splitList(p.value, ',') {
				f.Categories = appendCapped(f.Categories, c)
			}
		}
	}
}

func cardFields(f *Fields, props []property) {
	f.UID = first(props, "UID")
	f.FN = text(first(props, "FN"))
	f.Description = text(first(props, "NOTE"))
	f.Org = strings.Join(splitList(first(props, "ORG"), ';'), ", ")
	for _, p := range props {
		switch p.name {
		case "EMAIL":
			f.Emails = appendCapped(f.Emails, text(p.value))
		case "TEL":
			f.Phones = appendCapped(f.Phones, strings.TrimPrefix(text(p.value), "tel:"))
		case "CATEGORIES":
			for _, c := range splitList(p.value, ',') {
				f.Categories = appendCapped(f.Categories, c)
			}
		}
	}
}

func first(props []property, name string) string {
	for _, p := range props {
		if p.name == name {
			return p.value
		}
	}
	return ""
}

func appendCapped(s []string, v string) []string {
	if v == "" || len(s) >= maxValues {
		return s
	}
	return append(s, v)
}

func mailto(v string) string {
	if len(v) >= 7 && strings.EqualFold(v[:7], "mailto:") {
		return v[7:]
	}
	return v
}

// unfold splits content lines and joins folded continuation lines.
// A builder per logical line keeps it linear: appending with += was
// quadratic for objects made of many continuation lines.
func unfold(data string) []string {
	var lines []string
	var cur strings.Builder
	for i, l := range strings.Split(data, "\n") {
		l = strings.TrimSuffix(l, "\r")
		if i > 0 && len(l) > 0 && (l[0] == ' ' || l[0] == '\t') {
			cur.WriteString(l[1:])
			continue
		}
		if i > 0 {
			lines = append(lines, cur.String())
			cur.Reset()
		}
		cur.WriteString(l)
	}
	return append(lines, cur.String())
}

// parseLine parses "NAME;P1=V1;P2="x:y":value". Group prefixes ("item1.EMAIL")
// are dropped; names and parameter names are upper-cased.
func parseLine(line string) (property, bool) {
	p := property{params: map[string]string{}}
	i := strings.IndexAny(line, ";:")
	if i <= 0 {
		return p, false
	}
	p.name = strings.ToUpper(line[:i])
	if dot := strings.LastIndexByte(p.name, '.'); dot >= 0 {
		p.name = p.name[dot+1:]
	}
	rest := line[i:]
	for len(rest) > 0 && rest[0] == ';' {
		rest = rest[1:]
		eq := strings.IndexAny(rest, "=;:")
		if eq < 0 {
			return p, false
		}
		key := strings.ToUpper(rest[:eq])
		if rest[eq] != '=' { // parameter without value (vCard 2.1 "TEL;CELL:")
			p.params[key] = ""
			rest = rest[eq:]
			continue
		}
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return p, false
			}
			val, rest = rest[1:end+1], rest[end+2:]
		} else {
			end := strings.IndexAny(rest, ";:")
			if end < 0 {
				return p, false
			}
			val, rest = rest[:end], rest[end:]
		}
		p.params[key] = val
	}
	if !strings.HasPrefix(rest, ":") {
		return p, false
	}
	p.value = rest[1:]
	return p, true
}

// text unescapes a TEXT value (RFC 5545 3.3.11).
func text(v string) string {
	if !strings.Contains(v, `\`) {
		return v
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			i++
			switch v[i] {
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte(v[i])
			}
			continue
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

// splitList splits on unescaped sep and unescapes and trims each element.
func splitList(v string, sep byte) []string {
	var out []string
	start := 0
	for i := 0; i <= len(v); i++ {
		if i == len(v) || v[i] == sep {
			if s := strings.TrimSpace(text(v[start:i])); s != "" {
				out = append(out, s)
			}
			start = i + 1
		} else if v[i] == '\\' {
			i++
		}
	}
	return out
}

// parseTime handles DATE, UTC DATE-TIME, DATE-TIME with TZID, and floating
// DATE-TIME (interpreted as UTC). Unknown TZIDs (e.g. Windows names) also
// fall back to UTC.
// shortcut: custom VTIMEZONE definitions are not evaluated; upgrade if search by time needs exact offsets for non-IANA zones.
func parseTime(p property) *time.Time {
	v := strings.TrimSpace(p.value)
	var t time.Time
	var err error
	switch {
	case len(v) == 8:
		t, err = time.Parse("20060102", v)
	case strings.HasSuffix(v, "Z"):
		t, err = time.Parse("20060102T150405Z", v)
	default:
		loc := time.UTC
		if tz := p.params["TZID"]; tz != "" {
			if l, lerr := time.LoadLocation(strings.TrimPrefix(tz, "/")); lerr == nil {
				loc = l
			}
		}
		t, err = time.ParseInLocation("20060102T150405", v, loc)
	}
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
