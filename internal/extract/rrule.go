// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A bounded RFC 5545 recurrence expander. All rule arithmetic happens on
// civil (wall clock) times, represented as time.Time in UTC; the caller maps
// them to instants with the event's zone. Supported: FREQ=YEARLY, MONTHLY,
// WEEKLY, DAILY, HOURLY, MINUTELY with INTERVAL, COUNT, UNTIL, BYMONTH,
// BYMONTHDAY, BYYEARDAY, BYDAY (with ordinals), BYHOUR, BYMINUTE, BYSETPOS,
// WKST. Anything else (SECONDLY, BYWEEKNO, BYSECOND) is reported as
// unsupported and the caller falls back to a conservative open range.

var errUnsupportedRule = errors.New("unsupported recurrence rule")

type weekdayNum struct {
	n  int // 0 = every, +1 first, -1 last, ...
	wd time.Weekday
}

type rrule struct {
	freq       string
	interval   int
	count      int
	until      time.Time // civil, or instant if untilUTC
	hasUntil   bool
	untilUTC   bool
	untilDate  bool // UNTIL was a DATE: inclusive day
	byMonth    []int
	byMonthDay []int
	byYearDay  []int
	byDay      []weekdayNum
	byHour     []int
	byMinute   []int
	bySetPos   []int
	wkst       time.Weekday
}

var weekdays = map[string]time.Weekday{"SU": time.Sunday, "MO": time.Monday, "TU": time.Tuesday, "WE": time.Wednesday,
	"TH": time.Thursday, "FR": time.Friday, "SA": time.Saturday}

func intList(v string, lo, hi int, allowNeg bool) ([]int, error) {
	var out []int
	for _, s := range strings.Split(v, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n == 0 && lo > 0 || n > hi || n < -hi || (n < 0 && !allowNeg) || (n >= 0 && n < lo) {
			return nil, errors.New("bad number list")
		}
		out = append(out, n)
	}
	if len(out) > 400 {
		return nil, errors.New("list too long")
	}
	return out, nil
}

// parseRRule parses an RRULE value. UNTIL is returned as parsed; the caller
// knows the zone.
func parseRRule(v string) (*rrule, error) {
	r := &rrule{interval: 1, wkst: time.Monday}
	for _, part := range strings.Split(strings.TrimSpace(v), ";") {
		k, val, ok := strings.Cut(part, "=")
		if !ok {
			if part == "" {
				continue
			}
			return nil, errors.New("bad rule part")
		}
		var err error
		switch strings.ToUpper(k) {
		case "FREQ":
			r.freq = strings.ToUpper(val)
			switch r.freq {
			case "YEARLY", "MONTHLY", "WEEKLY", "DAILY", "HOURLY", "MINUTELY":
			default:
				return nil, errUnsupportedRule
			}
		case "INTERVAL":
			if r.interval, err = strconv.Atoi(val); err != nil || r.interval < 1 || r.interval > 10000 {
				return nil, errors.New("bad INTERVAL")
			}
		case "COUNT":
			if r.count, err = strconv.Atoi(val); err != nil || r.count < 1 {
				return nil, errors.New("bad COUNT")
			}
		case "UNTIL":
			val = strings.TrimSpace(val)
			r.hasUntil = true
			switch {
			case len(val) == 8:
				r.until, err = time.Parse("20060102", val)
				r.untilDate = true
			case strings.HasSuffix(val, "Z"):
				r.until, err = time.Parse("20060102T150405Z", val)
				r.untilUTC = true
			default:
				r.until, err = time.Parse("20060102T150405", val)
			}
			if err != nil {
				return nil, errors.New("bad UNTIL")
			}
		case "BYMONTH":
			r.byMonth, err = intList(val, 1, 12, false)
		case "BYMONTHDAY":
			r.byMonthDay, err = intList(val, 1, 31, true)
		case "BYYEARDAY":
			r.byYearDay, err = intList(val, 1, 366, true)
		case "BYHOUR":
			r.byHour, err = intList(val, 0, 23, false)
		case "BYMINUTE":
			r.byMinute, err = intList(val, 0, 59, false)
		case "BYSETPOS":
			r.bySetPos, err = intList(val, 1, 366, true)
		case "BYDAY":
			for _, d := range strings.Split(val, ",") {
				d = strings.ToUpper(strings.TrimSpace(d))
				if len(d) < 2 {
					return nil, errors.New("bad BYDAY")
				}
				wd, ok := weekdays[d[len(d)-2:]]
				if !ok {
					return nil, errors.New("bad BYDAY")
				}
				n := 0
				if num := d[:len(d)-2]; num != "" {
					if n, err = strconv.Atoi(num); err != nil || n == 0 || n > 53 || n < -53 {
						return nil, errors.New("bad BYDAY")
					}
				}
				r.byDay = append(r.byDay, weekdayNum{n, wd})
			}
		case "WKST":
			wd, ok := weekdays[strings.ToUpper(val)]
			if !ok {
				return nil, errors.New("bad WKST")
			}
			r.wkst = wd
		case "BYWEEKNO", "BYSECOND":
			return nil, errUnsupportedRule
		default:
			// X- and unknown parts are ignored (RFC 5545 allows extensions)
		}
		if err != nil {
			return nil, err
		}
	}
	if r.freq == "" {
		return nil, errors.New("FREQ missing")
	}
	// Bounds the candidates per period (YEARLY: 366 days x hours x minutes).
	if len(r.byHour)*max(len(r.byMinute), 1) > 48 {
		return nil, errUnsupportedRule
	}
	// Ordinal BYDAY is only defined for MONTHLY and YEARLY.
	if r.freq != "MONTHLY" && r.freq != "YEARLY" {
		for _, d := range r.byDay {
			if d.n != 0 {
				return nil, errors.New("ordinal BYDAY with " + r.freq)
			}
		}
	}
	return r, nil
}

func daysIn(y int, m time.Month) int { return time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day() }

func matchNum(list []int, v, size int) bool {
	for _, n := range list {
		if n == v || (n < 0 && size+n+1 == v) {
			return true
		}
	}
	return false
}

// dayMatches applies BYMONTH, BYYEARDAY, BYMONTHDAY and BYDAY to day d.
// ordinal BYDAY counts within the month (MONTHLY, or YEARLY with BYMONTH)
// or within the year.
func (r *rrule) dayMatches(d time.Time) bool {
	y, m, day := d.Date()
	if len(r.byMonth) > 0 && !slices.Contains(r.byMonth, int(m)) {
		return false
	}
	ylen := 365
	if daysIn(y, time.February) == 29 {
		ylen = 366
	}
	if len(r.byYearDay) > 0 && !matchNum(r.byYearDay, d.YearDay(), ylen) {
		return false
	}
	if len(r.byMonthDay) > 0 && !matchNum(r.byMonthDay, day, daysIn(y, m)) {
		return false
	}
	if len(r.byDay) > 0 {
		inMonth := r.freq == "MONTHLY" || (r.freq == "YEARLY" && len(r.byMonth) > 0)
		ok := false
		for _, bd := range r.byDay {
			if bd.wd != d.Weekday() {
				continue
			}
			if bd.n == 0 {
				ok = true
				break
			}
			var nth, last int // occurrence of this weekday in the month/year, and how many there are
			if inMonth {
				nth, last = (day-1)/7+1, (daysIn(y, m)-day)/7
			} else {
				nth, last = (d.YearDay()-1)/7+1, (ylen-d.YearDay())/7
			}
			if bd.n == nth || (bd.n < 0 && -bd.n == last+1) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// period returns the civil days to test in the k-th period after start.
func (r *rrule) period(start time.Time, k int) (first time.Time, days int) {
	y, m, d := start.Date()
	switch r.freq {
	case "YEARLY":
		yy := y + k*r.interval
		return time.Date(yy, 1, 1, 0, 0, 0, 0, time.UTC), 365 + boolInt(daysIn(yy, time.February) == 29)
	case "MONTHLY":
		t := time.Date(y, m+time.Month(k*r.interval), 1, 0, 0, 0, 0, time.UTC)
		return t, daysIn(t.Year(), t.Month())
	case "WEEKLY":
		back := (int(start.Weekday()) - int(r.wkst) + 7) % 7
		return time.Date(y, m, d-back+7*k*r.interval, 0, 0, 0, 0, time.UTC), 7
	}
	return time.Date(y, m, d+k*r.interval, 0, 0, 0, 0, time.UTC), 1 // DAILY
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// expand calls emit with every occurrence (civil, ascending, DTSTART first)
// until emit returns false, COUNT or UNTIL ends the series, or the safety
// limit of empty periods is reached. toUTC maps civil times to instants
// (for an UNTIL in UTC). It returns false if the series ended by itself.
func (r *rrule) expand(start time.Time, toUTC func(time.Time) time.Time, emit func(time.Time) bool) bool {
	n := 0
	past := func(t time.Time) bool {
		switch {
		case !r.hasUntil:
			return false
		case r.untilUTC:
			return toUTC(t).After(r.until)
		case r.untilDate:
			return t.Truncate(24 * time.Hour).After(r.until)
		}
		return t.After(r.until)
	}
	out := func(t time.Time) (cont, more bool) {
		if past(t) {
			return false, false
		}
		n++
		if !emit(t) {
			return false, true
		}
		if r.count > 0 && n >= r.count {
			return false, false
		}
		return true, true
	}
	if cont, more := out(start); !cont { // DTSTART is always the first instance
		return more
	}
	hours := r.byHour
	if len(hours) == 0 {
		hours = []int{start.Hour()}
	}
	minutes := r.byMinute
	if len(minutes) == 0 {
		minutes = []int{start.Minute()}
	}
	if r.freq == "HOURLY" || r.freq == "MINUTELY" {
		step := time.Hour
		if r.freq == "MINUTELY" {
			step = time.Minute
		}
		for k, empty := 1, 0; empty < 100000; k++ {
			t := start.Add(time.Duration(k*r.interval) * step)
			if !r.dayMatches(t) || (len(r.byHour) > 0 && !slices.Contains(r.byHour, t.Hour())) ||
				(len(r.byMinute) > 0 && !slices.Contains(r.byMinute, t.Minute())) {
				empty++
				continue
			}
			empty = 0
			if cont, more := out(t); !cont {
				return more
			}
		}
		return false
	}
	// Default day selection when no BYxxx day rule is given (RFC 5545 §3.3.10).
	rule := *r
	if len(r.byYearDay) == 0 && len(r.byMonthDay) == 0 && len(r.byDay) == 0 {
		switch r.freq {
		case "YEARLY":
			if len(rule.byMonth) == 0 {
				rule.byMonth = []int{int(start.Month())}
			}
			rule.byMonthDay = []int{start.Day()}
		case "MONTHLY":
			rule.byMonthDay = []int{start.Day()}
		case "WEEKLY":
			rule.byDay = []weekdayNum{{0, start.Weekday()}}
		}
	}
	for k, empty := 0, 0; empty < 1000; k++ {
		first, days := rule.period(start, k)
		var cands []time.Time
		for i := range days {
			d := first.AddDate(0, 0, i)
			if !rule.dayMatches(d) {
				continue
			}
			for _, h := range hours {
				for _, mi := range minutes {
					cands = append(cands, time.Date(d.Year(), d.Month(), d.Day(), h, mi, start.Second(), 0, time.UTC))
				}
			}
		}
		slices.SortFunc(cands, func(a, b time.Time) int { return a.Compare(b) })
		if len(r.bySetPos) > 0 {
			var sel []time.Time
			for _, p := range r.bySetPos {
				switch {
				case p > 0 && p <= len(cands):
					sel = append(sel, cands[p-1])
				case p < 0 && -p <= len(cands):
					sel = append(sel, cands[len(cands)+p])
				}
			}
			slices.SortFunc(sel, func(a, b time.Time) int { return a.Compare(b) })
			cands = slices.Compact(sel)
		}
		emitted := false
		for _, t := range cands {
			if !t.After(start) {
				continue
			}
			emitted = true
			if cont, more := out(t); !cont {
				return more
			}
		}
		if emitted {
			empty = 0
		} else {
			empty++ // e.g. BYMONTHDAY=31 in short months, or a rule that never matches
		}
	}
	return false
}
