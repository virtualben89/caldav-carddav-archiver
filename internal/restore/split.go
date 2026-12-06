// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Split restores: some servers accept only one component type per calendar.
// They refuse a MKCALENDAR with VEVENT+VTODO, or a PUT of a VTODO into a
// calendar created for events, with CALDAV:supported-calendar-component
// (RFC 4791 §5.3.2.1). The job then keeps the main calendar for the primary
// component (VEVENT if present) and creates one more new calendar per other
// component, "<name> (Tasks)" etc. The splits are stored on the job before
// they are created, so a resumed job routes every item the same way.

// componentRefused reports whether err is the server refusing a component.
func componentRefused(err error) bool {
	var we *dav.WriteError
	return errors.As(err, &we) && we.Code >= 400 && we.Code < 500 &&
		(we.Condition == "supported-calendar-component" || we.Condition == "supported-calendar-component-set")
}

// itemComponent returns the first top-level component (VEVENT, VTODO, ...)
// of an iCalendar object, "" if there is none.
func itemComponent(raw string) string {
	var stack []string
	for _, l := range splitLines(raw) {
		p, ok := parseLine(l.text)
		if !ok {
			continue
		}
		switch p.name {
		case "BEGIN":
			stack = append(stack, strings.ToUpper(strings.TrimSpace(p.value)))
			if len(stack) == 2 && stack[0] == "VCALENDAR" && uidComponents[stack[1]] {
				return stack[1]
			}
		case "END":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return ""
}

// primaryComponent is the component that stays in the main calendar.
func primaryComponent(comps []string) string {
	if slices.Contains(comps, "VEVENT") || len(comps) == 0 {
		return "VEVENT"
	}
	return comps[0]
}

var splitSuffix = map[string]map[string]string{
	"en": {"VEVENT": "Events", "VTODO": "Tasks", "VJOURNAL": "Journal", "VFREEBUSY": "Free/busy"},
	"de": {"VEVENT": "Termine", "VTODO": "Aufgaben", "VJOURNAL": "Journal", "VFREEBUSY": "Frei/Gebucht"},
}

// splitName is "<name> (Tasks)" in the instance language (the notification
// language setting), the base cut so the result stays within 200 characters.
func (e *Engine) splitName(ctx context.Context, base, comp string) string {
	lang, err := e.st.StringSetting(ctx, store.SettingNotifyLanguage, "en")
	if err != nil || splitSuffix[lang] == nil {
		lang = "en"
	}
	suf := splitSuffix[lang][comp]
	if suf == "" {
		suf = comp
	}
	if r := []rune(base); len(r) > 180 {
		base = string(r[:180])
	}
	return base + " (" + suf + ")"
}

// splitSegment derives the URL segment of a split from the job's segment.
func splitSegment(base, comp string) string {
	suf := "-" + strings.ToLower(strings.TrimPrefix(comp, "V"))
	if len(base)+len(suf) > 80 {
		base = base[:80-len(suf)]
	}
	return base + suf
}

// target is the collection items of comp are written to.
func (e *Engine) target(job *store.RestoreJob, comp string) string {
	e.splitMu.Lock()
	defer e.splitMu.Unlock()
	for _, s := range job.Splits {
		if s.Component == comp && s.Href != "" {
			return s.Href
		}
	}
	return job.CollectionHref
}

// ensureSplit returns the split calendar for comp, creating it once (or
// adopting it by the job marker when its creation result was lost).
func (e *Engine) ensureSplit(ctx context.Context, w *dav.Writer, job *store.RestoreJob, comp string) (string, error) {
	e.splitMu.Lock()
	defer e.splitMu.Unlock()
	i := slices.IndexFunc(job.Splits, func(s store.RestoreSplit) bool { return s.Component == comp })
	if i < 0 {
		job.Splits = append(job.Splits, store.RestoreSplit{Component: comp, Name: e.splitName(ctx, job.CollectionName, comp),
			Segment: splitSegment(job.CollectionSegment, comp)})
		i = len(job.Splits) - 1
	}
	sp := &job.Splits[i]
	if sp.Href != "" {
		return sp.Href, nil
	}
	if sp.Attempted {
		if href, err := w.Adopt(ctx, dav.KindCalendar, sp.Segment, e.marker(job.ID)); err == nil {
			sp.Href = href
			return href, e.st.SetRestoreSplits(ctx, job.ID, job.Components, job.Splits)
		}
	}
	sp.Attempted = true
	if err := e.st.SetRestoreSplits(ctx, job.ID, job.Components, job.Splits); err != nil {
		return "", err
	}
	href, err := w.CreateCollection(ctx, dav.KindCalendar, sp.Segment,
		dav.CollectionProps{DisplayName: sp.Name, Description: e.description(job), Components: []string{comp}})
	if err != nil {
		return "", err
	}
	sp.Href = href
	return href, e.st.SetRestoreSplits(ctx, job.ID, job.Components, job.Splits)
}
