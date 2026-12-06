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
	maxDepth   = 16
	maxValues  = 1000 // per multi-valued field
	maxOccur   = 1000 // expanded occurrences per object
	maxZones   = 50   // VTIMEZONE definitions per object
	horizonYrs = 10   // expansion stops this many years after max(DTSTART, now)
)

// nowFunc is the clock for the expansion horizon (tests fix it).
var nowFunc = time.Now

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
	// Occur lists the occurrences of an event or task (UTC, sorted by start)
	// for the date filter; see occurrences.
	Occur []Span
}

// Span is one occurrence [Start, End] in UTC, both inclusive. Open marks a
// series that continues beyond its expanded occurrences: it covers
// everything from Start until End, or forever if End is zero.
type Span struct {
	Start, End time.Time
	Open       bool
}

type property struct {
	name   string
	params map[string]string
	value  string
}

// component is one BEGIN/END block with its properties and sub-components.
type component struct {
	name     string
	props    []property
	children []*component
}

// Parse extracts fields from a calendar object resource or a vCard.
func Parse(raw []byte) Fields {
	f := Fields{Kind: "other"}
	root := parseTree(string(raw))
	if root == nil {
		return f
	}
	if root.name == "VCARD" {
		f.Kind = "contact"
		cardFields(&f, root.props)
		return f
	}
	master, overrides := mainOf(root)
	if master == nil {
		return f
	}
	f.Kind = "event"
	if master.name == "VTODO" {
		f.Kind = "todo"
	}
	calendarFields(&f, root, master, overrides)
	return f
}

// parseTree returns the first top-level VCALENDAR or VCARD as a tree.
// Nesting deeper than maxDepth makes the object unreadable (nil);
// unterminated components keep what was read.
func parseTree(data string) *component {
	var stack, tops []*component
lines:
	for _, line := range unfold(data) {
		p, valid := parseLine(line)
		if !valid {
			continue
		}
		switch p.name {
		case "BEGIN":
			c := &component{name: strings.ToUpper(strings.TrimSpace(p.value))}
			if len(stack) >= maxDepth {
				return nil
			}
			if len(stack) == 0 {
				tops = append(tops, c)
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, c)
			}
			stack = append(stack, c)
			continue
		case "END":
			if len(stack) == 0 {
				break lines
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if len(stack) > 0 {
			cur := stack[len(stack)-1]
			cur.props = append(cur.props, p)
		}
	}
	for _, t := range tops {
		if t.name == "VCALENDAR" || t.name == "VCARD" {
			return t
		}
	}
	return nil
}

// mainOf returns the master VEVENT/VTODO of a calendar object (the first one
// without RECURRENCE-ID, else the first) and its recurrence overrides.
func mainOf(cal *component) (*component, []*component) {
	var all []*component
	for _, c := range cal.children {
		if c.name == "VEVENT" || c.name == "VTODO" {
			all = append(all, c)
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	master := all[0]
	for _, c := range all {
		if first(c.props, "RECURRENCE-ID") == "" {
			master = c
			break
		}
	}
	uid := first(master.props, "UID")
	var overrides []*component
	for _, c := range all {
		if c != master && c.name == master.name && first(c.props, "RECURRENCE-ID") != "" && first(c.props, "UID") == uid &&
			len(overrides) < maxValues {
			overrides = append(overrides, c)
		}
	}
	return master, overrides
}

func calendarFields(f *Fields, cal, master *component, overrides []*component) {
	props := master.props
	f.UID = first(props, "UID")
	f.Summary = text(first(props, "SUMMARY"))
	f.Description = text(first(props, "DESCRIPTION"))
	f.Location = text(first(props, "LOCATION"))
	f.Status = strings.ToUpper(first(props, "STATUS"))
	f.RRule = first(props, "RRULE")
	f.Organizer = mailto(first(props, "ORGANIZER"))
	for _, p := range props {
		switch p.name {
		case "ATTENDEE":
			f.Attendees = appendCapped(f.Attendees, mailto(p.value))
		case "CATEGORIES":
			for _, c := range splitList(p.value, ',') {
				f.Categories = appendCapped(f.Categories, c)
			}
		}
	}
	cx := &calCtx{vtz: map[string]*vtimezone{}}
	for _, c := range cal.children {
		if c.name == "VTIMEZONE" && len(cx.vtz) < maxZones {
			if id := strings.TrimSpace(first(c.props, "TZID")); id != "" {
				cx.vtz[id] = newVTimezone(c)
			}
		}
	}
	start, okStart := cx.value(master, "DTSTART")
	if okStart {
		t := start.utc()
		f.Start = &t
	}
	if v, ok := cx.value(master, "DUE"); ok {
		t := v.utc()
		f.Due = &t
	}
	if v, ok := cx.value(master, "DTEND"); ok {
		t := v.utc()
		f.End = &t
	} else if d, ok := parseDuration(first(props, "DURATION")); ok && okStart {
		t := start.utc().Add(d)
		f.End = &t
	}
	f.Occur = cx.occurrences(f, master, overrides)
}

// first returns the value of the first property name.
func first(props []property, name string) string {
	for _, p := range props {
		if p.name == name {
			return p.value
		}
	}
	return ""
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
