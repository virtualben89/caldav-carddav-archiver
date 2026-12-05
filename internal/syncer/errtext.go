// SPDX-License-Identifier: AGPL-3.0-only

package syncer

import (
	"regexp"
	"strconv"

	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
)

// Stored run/guard error texts stay English and greppable; the UI renders them
// through Localize, which recognizes the guard messages and the category tag
// ("[auth] ") that tagged() puts in front of raw DAV/network errors.

const (
	fmtGuardEmpty = "safety guard: server listed 0 items but the archive has %d; deletions not applied"
	fmtGuardItems = "safety guard: %d of %d items would be deleted (more than %d%% and more than %d); deletions not applied"
	fmtGuardCols  = "safety guard: all %d %s collections vanished at once; not marking them deleted"
)

var (
	reGuardEmpty = regexp.MustCompile(`safety guard: server listed 0 items but the archive has (\d+); deletions not applied`)
	reGuardItems = regexp.MustCompile(`safety guard: (\d+) of (\d+) items would be deleted \(more than (\d+)% and more than (\d+)\); deletions not applied`)
	reGuardCols  = regexp.MustCompile(`safety guard: all (\d+) (\w+) collections vanished at once; not marking them deleted`)
	reTag        = regexp.MustCompile(`\[(auth|network|tls|not_found)\] `)
)

// tagged prefixes err's text with its category (nothing for "other").
func tagged(err error) string {
	if k := importer.Classify(err); k != "other" {
		return "[" + k + "] " + err.Error()
	}
	return err.Error()
}

// Localize renders a stored error text with t (keys err.guard_empty,
// err.guard_items, err.guard_collections, err.cat.<kind>). Other text is
// returned unchanged apart from the category tag.
func Localize(text string, t func(key string, args ...any) string) string {
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	text = reGuardItems.ReplaceAllStringFunc(text, func(m string) string {
		g := reGuardItems.FindStringSubmatch(m)
		return t("err.guard_items", num(g[1]), num(g[2]), num(g[3]), num(g[4]))
	})
	text = reGuardEmpty.ReplaceAllStringFunc(text, func(m string) string {
		return t("err.guard_empty", num(reGuardEmpty.FindStringSubmatch(m)[1]))
	})
	text = reGuardCols.ReplaceAllStringFunc(text, func(m string) string {
		g := reGuardCols.FindStringSubmatch(m)
		return t("err.guard_collections", num(g[1]), g[2])
	})
	return reTag.ReplaceAllStringFunc(text, func(m string) string {
		return t("err.cat."+reTag.FindStringSubmatch(m)[1]) + ": "
	})
}
