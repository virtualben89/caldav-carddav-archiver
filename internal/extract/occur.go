// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// calCtx resolves times of one calendar object (its VTIMEZONEs).
type calCtx struct {
	vtz map[string]*vtimezone
}

// tval is a DATE or DATE-TIME value: civil time plus the zone mapping it to
// an instant. DATE values and floating times count as UTC (all-day dates
// stay plain dates, as before).
type tval struct {
	civil time.Time
	z     zone
	date  bool
}

func (v tval) utc() time.Time { return v.z.toUTC(v.civil) }

// parse reads one value with the TZID parameter of its property.
func (cx *calCtx) parse(s, tzid string) (tval, bool) {
	c, utc, ok := civilTime(s)
	if !ok {
		return tval{}, false
	}
	v := tval{civil: c, z: utcZone{}, date: len(strings.TrimSpace(s)) == 8}
	if !utc && !v.date && tzid != "" {
		v.z = resolveZone(tzid, cx.vtz)
	}
	return v, true
}

func (cx *calCtx) value(c *component, name string) (tval, bool) {
	for _, p := range c.props {
		if p.name == name {
			return cx.parse(p.value, p.params["TZID"])
		}
	}
	return tval{}, false
}

// parseDuration reads an RFC 5545 DURATION ("P1D", "PT1H30M", "-P2W").
func parseDuration(v string) (time.Duration, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	neg := strings.HasPrefix(v, "-")
	v = strings.TrimLeft(v, "+-")
	if !strings.HasPrefix(v, "P") || len(v) < 3 {
		return 0, false
	}
	var d time.Duration
	inTime, num := false, ""
	units := map[byte]time.Duration{'W': 7 * 24 * time.Hour, 'D': 24 * time.Hour}
	for i := 1; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= '0' && c <= '9':
			num += string(c)
			if len(num) > 6 {
				return 0, false
			}
		case c == 'T':
			inTime = true
		default:
			u := units[c]
			if inTime {
				u = map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second}[c]
			}
			n, err := strconv.Atoi(num)
			if u == 0 || err != nil {
				return 0, false
			}
			d += time.Duration(n) * u
			num = ""
		}
	}
	if num != "" {
		return 0, false
	}
	if neg {
		d = -d
	}
	return d, true
}

// occurrences expands an event or task for the date filter: DTSTART plus
// RRULE (bounded: at most maxOccur occurrences, none starting more than
// horizonYrs years after max(DTSTART, now)), RDATE, minus EXDATE and the
// instances replaced by recurrence overrides, plus the overrides' own times.
// A series cut by the bounds ends in an open span from the next occurrence
// to UNTIL (or forever); an unsupported rule becomes an open span from
// DTSTART. Each span lasts as long as the master (DTEND, DURATION or DUE
// minus DTSTART).
func (cx *calCtx) occurrences(f *Fields, master *component, overrides []*component) []Span {
	start, ok := cx.value(master, "DTSTART")
	if !ok {
		if f.Due != nil {
			return []Span{{Start: *f.Due, End: *f.Due}}
		}
		return nil
	}
	s0 := start.utc()
	var dur time.Duration
	switch {
	case f.End != nil:
		dur = f.End.Sub(s0)
	case f.Due != nil:
		dur = f.Due.Sub(s0)
	}
	dur = max(dur, 0)

	excluded := map[int64]bool{}
	excludedDays := map[string]bool{}
	exclude := func(v tval) {
		if v.date {
			excludedDays[v.civil.Format(time.DateOnly)] = true
		} else {
			excluded[v.utc().Unix()] = true
		}
	}
	for _, p := range master.props {
		if p.name == "EXDATE" {
			for _, s := range strings.Split(p.value, ",") {
				if v, ok := cx.parse(s, p.params["TZID"]); ok && len(excluded)+len(excludedDays) < maxValues {
					exclude(v)
				}
			}
		}
	}
	var spans []Span
	for _, o := range overrides {
		if rid, ok := cx.value(o, "RECURRENCE-ID"); ok {
			exclude(rid)
			if os, ok := cx.value(o, "DTSTART"); ok {
				oe := os.utc().Add(dur)
				if e, ok := cx.value(o, "DTEND"); ok {
					oe = e.utc()
				} else if d, ok := parseDuration(first(o.props, "DURATION")); ok {
					oe = os.utc().Add(d)
				}
				spans = append(spans, span(os.utc(), oe))
			} else {
				spans = append(spans, span(rid.utc(), rid.utc().Add(dur))) // moved nowhere: keeps its slot
			}
		}
	}
	isExcluded := func(c time.Time, s time.Time) bool {
		return excluded[s.Unix()] || excludedDays[c.Format(time.DateOnly)]
	}

	rules := []string{}
	for _, p := range master.props {
		if p.name == "RRULE" && len(rules) < 4 {
			rules = append(rules, p.value)
		}
	}
	horizon := s0
	if now := nowFunc().UTC(); now.After(horizon) {
		horizon = now
	}
	horizon = horizon.AddDate(horizonYrs, 0, 0)
	n := 0
	var tail *Span
	openTail := func(from time.Time, r *rrule) {
		t := Span{Start: from, Open: true}
		if r != nil && r.hasUntil {
			u := r.until
			if !r.untilUTC {
				u = start.z.toUTC(u)
				if r.untilDate {
					u = u.Add(24*time.Hour - time.Second)
				}
			}
			t.End = u
		}
		if tail == nil || t.Start.Before(tail.Start) {
			tail = &t
		}
	}
	for _, rs := range rules {
		r, err := parseRRule(rs)
		if err != nil {
			openTail(s0, nil) // unknown pattern: matches every range from DTSTART on
			continue
		}
		var cut time.Time
		more := r.expand(start.civil, start.z.toUTC, func(c time.Time) bool {
			s := start.z.toUTC(c)
			if n >= maxOccur || s.After(horizon) {
				cut = s
				return false
			}
			if !isExcluded(c, s) {
				spans = append(spans, span(s, s.Add(dur)))
				n++
			}
			return true
		})
		if more {
			openTail(cut, r)
		}
	}
	if len(rules) == 0 {
		spans = append(spans, span(s0, s0.Add(dur)))
	}
	for _, p := range master.props {
		if p.name != "RDATE" {
			continue
		}
		for _, s := range strings.Split(p.value, ",") {
			if n >= maxOccur {
				break
			}
			a, b, isPeriod := strings.Cut(s, "/") // PERIOD: start/end or start/duration
			v, ok := cx.parse(a, p.params["TZID"])
			if !ok || isExcluded(v.civil, v.utc()) {
				continue
			}
			e := v.utc().Add(dur)
			if isPeriod {
				if d, ok := parseDuration(b); ok {
					e = v.utc().Add(d)
				} else if ev, ok := cx.parse(b, p.params["TZID"]); ok {
					e = ev.utc()
				}
			}
			spans = append(spans, span(v.utc(), e))
			n++
		}
	}
	if tail != nil {
		spans = append(spans, *tail)
	}
	slices.SortFunc(spans, func(a, b Span) int { return a.Start.Compare(b.Start) })
	return spans
}

// span builds a closed span; an end before the start (broken data) is
// clamped to the start.
func span(s, e time.Time) Span {
	if e.Before(s) {
		e = s
	}
	return Span{Start: s, End: e}
}
