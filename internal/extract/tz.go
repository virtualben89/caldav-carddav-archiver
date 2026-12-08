// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// zone maps a civil (wall clock) time to an instant.
type zone interface {
	toUTC(civil time.Time) time.Time
}

type utcZone struct{}

func (utcZone) toUTC(c time.Time) time.Time { return c }

type ianaZone struct{ loc *time.Location }

func (z ianaZone) toUTC(c time.Time) time.Time {
	return time.Date(c.Year(), c.Month(), c.Day(), c.Hour(), c.Minute(), c.Second(), 0, z.loc).UTC()
}

var (
	locMu    sync.Mutex
	locCache = map[string]*time.Location{} // nil value = not an IANA name
)

// loadIANA loads an IANA zone (cached; "Local" and "" are refused).
func loadIANA(name string) *time.Location {
	if name == "" || name == "Local" || len(name) > 64 {
		return nil
	}
	locMu.Lock()
	defer locMu.Unlock()
	if loc, ok := locCache[name]; ok {
		return loc
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = nil
	}
	if len(locCache) < 2000 { // bounded: TZIDs come from untrusted data
		locCache[name] = loc
	}
	return loc
}

// resolveZone picks the zone for a TZID: an IANA name, else the object's own
// VTIMEZONE definition, else a Windows zone name (CLDR mapping, as written
// by Outlook/Exchange), else a path ending in an IANA name
// ("/mozilla.org/20050126_1/Europe/Berlin"), else UTC.
func resolveZone(tzid string, vtz map[string]*vtimezone) zone {
	tzid = strings.TrimSpace(tzid)
	if tzid == "" {
		return utcZone{}
	}
	if loc := loadIANA(tzid); loc != nil {
		return ianaZone{loc}
	}
	if z := vtz[tzid]; z != nil && len(z.obs) > 0 {
		return z
	}
	if name, ok := windowsZones[tzid]; ok {
		if loc := loadIANA(name); loc != nil {
			return ianaZone{loc}
		}
	}
	for i := 0; i < len(tzid); i++ {
		if tzid[i] == '/' {
			if loc := loadIANA(tzid[i+1:]); loc != nil {
				return ianaZone{loc}
			}
		}
	}
	return utcZone{}
}

// observance is a STANDARD or DAYLIGHT part of a VTIMEZONE.
type observance struct {
	start    time.Time // civil, in the offset before the onset
	from, to int       // TZOFFSETFROM / TZOFFSETTO in seconds
	rule     *rrule
	rdates   []time.Time // civil; with a COUNT rule also its expanded onsets
}

// vtimezone is a time zone defined inside the object (RFC 5545 §3.6.5).
type vtimezone struct {
	obs []observance

	mu    sync.Mutex
	years map[int][]onset // cached onsets per year
}

type onset struct {
	at time.Time // civil, local time before the change
	to int
}

func parseOffset(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if len(v) != 5 && len(v) != 7 || (v[0] != '+' && v[0] != '-') {
		return 0, false
	}
	h, err1 := strconv.Atoi(v[1:3])
	m, err2 := strconv.Atoi(v[3:5])
	s := 0
	var err3 error
	if len(v) == 7 {
		s, err3 = strconv.Atoi(v[5:7])
	}
	if err1 != nil || err2 != nil || err3 != nil || h > 23 || m > 59 || s > 59 {
		return 0, false
	}
	off := h*3600 + m*60 + s
	if v[0] == '-' {
		off = -off
	}
	return off, true
}

// newVTimezone builds a zone from a VTIMEZONE component.
func newVTimezone(c *component) *vtimezone {
	z := &vtimezone{years: map[int][]onset{}}
	for _, ch := range c.children {
		if ch.name != "STANDARD" && ch.name != "DAYLIGHT" {
			continue
		}
		var o observance
		var ok1, ok2 bool
		o.from, ok1 = parseOffset(first(ch.props, "TZOFFSETFROM"))
		o.to, ok2 = parseOffset(first(ch.props, "TZOFFSETTO"))
		start, _, ok3 := civilTime(first(ch.props, "DTSTART"))
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		o.start = start
		if rr := first(ch.props, "RRULE"); rr != "" {
			if r, err := parseRRule(rr); err == nil && r.freq == "YEARLY" {
				o.rule = r
			}
		}
		if o.rule != nil && o.rule.count > 0 {
			// COUNT pins the series to its DTSTART: expand it once (bounded)
			// instead of again for every year.
			off := o.from
			o.rule.expand(o.start, func(c time.Time) time.Time { return c.Add(-time.Duration(off) * time.Second) }, func(t time.Time) bool {
				o.rdates = append(o.rdates, t)
				return len(o.rdates) < maxValues
			})
			o.rule = nil
		}
		for _, p := range ch.props {
			if p.name == "RDATE" {
				for _, v := range strings.Split(p.value, ",") {
					if t, _, ok := civilTime(v); ok && len(o.rdates) < maxValues {
						o.rdates = append(o.rdates, t)
					}
				}
			}
		}
		z.obs = append(z.obs, o)
	}
	return z
}

// onsetsIn returns the observance onsets in year y (cached).
func (z *vtimezone) onsetsIn(y int) []onset {
	z.mu.Lock()
	defer z.mu.Unlock()
	if v, ok := z.years[y]; ok {
		return v
	}
	var out []onset
	for _, o := range z.obs {
		if o.start.Year() == y {
			out = append(out, onset{o.start, o.to})
		}
		for _, t := range o.rdates {
			if t.Year() == y {
				out = append(out, onset{t, o.to})
			}
		}
		if o.rule == nil || y < o.start.Year() {
			continue
		}
		// Expand from the start of the previous year when there is no COUNT
		// (a yearly pattern is the same every year), so a DTSTART of 1601
		// costs nothing; the shifted start itself is not an onset.
		from, shifted := o.start, false
		if o.rule.count == 0 && y-1 > o.start.Year() {
			from, shifted = time.Date(y-1, o.start.Month(), o.start.Day(), o.start.Hour(), o.start.Minute(), o.start.Second(), 0, time.UTC), true
		}
		off := o.from
		first := true
		o.rule.expand(from, func(c time.Time) time.Time { return c.Add(-time.Duration(off) * time.Second) }, func(t time.Time) bool {
			if first && shifted {
				first = false
				return true
			}
			first = false
			if t.Year() > y {
				return false
			}
			if t.Year() == y && !t.Equal(o.start) {
				out = append(out, onset{t, o.to})
			}
			return true
		})
	}
	if len(z.years) < 1000 {
		z.years[y] = out
	}
	return out
}

func (z *vtimezone) toUTC(c time.Time) time.Time {
	var best onset
	found := false
	for _, y := range []int{c.Year() - 1, c.Year()} {
		for _, o := range z.onsetsIn(y) {
			if !o.at.After(c) && (!found || o.at.After(best.at)) {
				best, found = o, true
			}
		}
	}
	off := 0
	switch {
	case found:
		off = best.to
	default: // before every onset in reach: the earliest observance's offset
		earliest := z.obs[0]
		for _, o := range z.obs[1:] {
			if o.start.Before(earliest.start) {
				earliest = o
			}
		}
		if c.Before(earliest.start) {
			off = earliest.from
		} else {
			// No onset within the last two years (e.g. a fixed-offset zone): the
			// latest observance start wins.
			latest := z.obs[0]
			for _, o := range z.obs[1:] {
				if o.start.After(latest.start) && !o.start.After(c) {
					latest = o
				}
			}
			off = latest.to
		}
	}
	return c.Add(-time.Duration(off) * time.Second)
}

// civilTime parses a DATE or DATE-TIME value as civil time; utc reports a
// trailing Z.
func civilTime(v string) (t time.Time, utc, ok bool) {
	v = strings.TrimSpace(v)
	var err error
	switch {
	case len(v) == 8:
		t, err = time.Parse("20060102", v)
	case strings.HasSuffix(v, "Z"):
		t, err = time.Parse("20060102T150405Z", v)
		utc = true
	default:
		t, err = time.Parse("20060102T150405", v)
	}
	return t, utc, err == nil
}
