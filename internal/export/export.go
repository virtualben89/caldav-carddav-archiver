// SPDX-License-Identifier: AGPL-3.0-only

// Package export streams an archive account or collection as a ZIP file:
// one file per item, one combined .ics/.vcf per collection and a
// manifest.json with hashes, optionally as of a point in time.
package export

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Options selects what to export.
type Options struct {
	AccountID      int64
	CollectionID   int64      // 0 = all collections of the account
	At             *time.Time // nil = now
	IncludeDeleted bool       // deleted items go to <collection>/deleted/
	Instance       string
	AppVersion     string
}

// Result summarizes a finished export.
type Result struct {
	Account string
	At      time.Time
	Items   int // item files written
}

// Manifest is written as manifest.json (last entry of the ZIP).
type Manifest struct {
	Format         string               `json:"format"`
	ExportedAt     time.Time            `json:"exported_at"`
	Instance       string               `json:"instance"`
	AppVersion     string               `json:"app_version"`
	PointInTime    time.Time            `json:"point_in_time"`
	Historical     bool                 `json:"point_in_time_requested"`
	IncludeDeleted bool                 `json:"include_deleted"`
	AccountID      int64                `json:"account_id"`
	Account        string               `json:"account"`
	Collections    []ManifestCollection `json:"collections"`
	Files          []ManifestFile       `json:"files"`
}

// ManifestCollection describes one exported collection.
type ManifestCollection struct {
	ID           int64  `json:"id"`
	Kind         string `json:"kind"`
	Href         string `json:"href"`
	Name         string `json:"name"`
	Dir          string `json:"dir"`
	Combined     string `json:"combined,omitempty"`
	CombinedSHA  string `json:"combined_sha256,omitempty"`
	CombinedSize int    `json:"combined_items,omitempty"`
}

// ManifestFile describes one item file.
type ManifestFile struct {
	Path         string    `json:"path"`
	CollectionID int64     `json:"collection_id"`
	ItemID       int64     `json:"item_id"`
	UID          string    `json:"uid"`
	Href         string    `json:"href"`
	Version      int       `json:"version"`
	SHA256       string    `json:"sha256"`
	FetchedAt    time.Time `json:"fetched_at"`
	Deleted      bool      `json:"deleted"`
}

// Write streams the export as a ZIP to w. Nothing is buffered beyond one
// item and the manifest metadata. store.ErrNotFound means the account or
// collection does not exist or is not visible to v.
func Write(ctx context.Context, st *store.Store, v store.Viewer, w io.Writer, o Options) (Result, error) {
	var res Result
	err := st.ExportSnapshot(ctx, v, o.At, func(sn *store.Snapshot) error {
		accID, email, err := sn.Account(ctx, o.AccountID)
		if err != nil {
			return err
		}
		cols, err := sn.Collections(ctx, accID, o.CollectionID)
		if err != nil {
			return err
		}
		if o.CollectionID > 0 && len(cols) == 0 {
			return store.ErrNotFound
		}
		res.Account, res.At = email, sn.At
		m := Manifest{Format: "cca-export/1", ExportedAt: time.Now().UTC(), Instance: o.Instance, AppVersion: o.AppVersion,
			PointInTime: sn.At.UTC(), Historical: o.At != nil, IncludeDeleted: o.IncludeDeleted, AccountID: accID, Account: email,
			Collections: []ManifestCollection{}, Files: []ManifestFile{}}
		zw := zip.NewWriter(w)
		root := SafeName(email)
		dirs := names{}
		for _, c := range cols {
			mc, err := writeCollection(ctx, sn, zw, root, dirs, c, o.IncludeDeleted, &m)
			if err != nil {
				return err
			}
			m.Collections = append(m.Collections, mc)
		}
		res.Items = len(m.Files)
		f, err := zw.CreateHeader(&zip.FileHeader{Name: "manifest.json", Method: zip.Deflate, Modified: m.ExportedAt})
		if err != nil {
			return err
		}
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		if err := enc.Encode(m); err != nil {
			return err
		}
		return zw.Close()
	})
	return res, err
}

func writeCollection(ctx context.Context, sn *store.Snapshot, zw *zip.Writer, root string, dirs names, c store.ExportCollection,
	includeDeleted bool, m *Manifest) (ManifestCollection, error) {
	name := c.DisplayName
	if strings.TrimSpace(name) == "" {
		name = hrefBase(c.Href)
	}
	dir := dirs.unique(SafeName(name), "")
	mc := ManifestCollection{ID: c.ID, Kind: c.Kind, Href: c.Href, Name: c.DisplayName, Dir: root + "/" + dir + "/"}
	files, deleted := names{}, names{}
	live := 0
	err := sn.Items(ctx, c.ID, includeDeleted, func(it store.ExportItem) error {
		base := it.UID
		if strings.TrimSpace(base) == "" {
			base = strings.TrimSuffix(strings.TrimSuffix(hrefBase(it.Href), ".ics"), ".vcf")
		}
		ext := ".ics"
		if isVCard(it.Kind, it.Raw) {
			ext = ".vcf"
		}
		p := mc.Dir + files.unique(SafeName(base), ext)
		if it.Deleted {
			p = mc.Dir + "deleted/" + deleted.unique(SafeName(base), ext)
		} else {
			live++
		}
		if err := writeFile(zw, p, it.FetchedAt, it.Raw); err != nil {
			return err
		}
		m.Files = append(m.Files, ManifestFile{Path: p, CollectionID: c.ID, ItemID: it.ItemID, UID: it.UID, Href: it.Href,
			Version: it.VersionNo, SHA256: hex.EncodeToString(it.SHA256), FetchedAt: it.FetchedAt.UTC(), Deleted: it.Deleted})
		return nil
	})
	if err != nil || live == 0 {
		return mc, err
	}
	// Second pass over the same snapshot: the combined file of live items.
	ext := ".ics"
	if c.Kind == "addressbook" {
		ext = ".vcf"
	}
	mc.Combined = root + "/" + dirs.unique(SafeName(name), ext)
	f, err := zw.CreateHeader(&zip.FileHeader{Name: mc.Combined, Method: zip.Deflate, Modified: sn.At.UTC()})
	if err != nil {
		return mc, err
	}
	h := sha256.New()
	out := io.MultiWriter(f, h)
	var cal *calendarWriter
	if ext == ".ics" {
		cal = newCalendarWriter(out)
	}
	err = sn.Items(ctx, c.ID, false, func(it store.ExportItem) error {
		mc.CombinedSize++
		if cal != nil {
			return cal.add(it.Raw)
		}
		_, err := io.WriteString(out, crlf(it.Raw))
		return err
	})
	if err == nil && cal != nil {
		err = cal.close()
	}
	mc.CombinedSHA = hex.EncodeToString(h.Sum(nil))
	return mc, err
}

func writeFile(zw *zip.Writer, name string, mod time.Time, data string) error {
	f, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: mod.UTC()})
	if err == nil {
		_, err = io.WriteString(f, data)
	}
	return err
}

func isVCard(kind, raw string) bool {
	return kind == "contact" || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(raw)), "BEGIN:VCARD")
}

// hrefBase is the unescaped last path segment of an href.
func hrefBase(href string) string {
	b := path.Base(strings.TrimRight(href, "/"))
	if u, err := url.PathUnescape(b); err == nil {
		b = u
	}
	if b == "." || b == "/" {
		return ""
	}
	return b
}

// maxNameBytes bounds a single path segment (well below common 255-byte limits).
const maxNameBytes = 80

// SafeName makes s a single, harmless path segment: letters and digits of
// any script plus - _ . @ + ( ) and space; everything else (slashes, control and
// format characters such as RTL overrides) becomes "_". Leading dots and
// spaces (hidden files, "..") and trailing dots/spaces (Windows) are removed,
// Windows device names are prefixed, and the length is capped.
func SafeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_.@+() ", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	n := strings.Trim(b.String(), ". ")
	for len(n) > maxNameBytes {
		_, size := utf8.DecodeLastRuneInString(n)
		n = strings.TrimRight(n[:len(n)-size], ". ")
	}
	if n == "" {
		return "_"
	}
	stem, _, _ := strings.Cut(strings.ToUpper(n), ".")
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		n = "_" + n
	}
	return n
}

// names hands out unique file names within one directory (case-insensitive,
// for case-insensitive file systems).
type names map[string]bool

// Names is the same allocator for other packages (restore resource names).
type Names = names

// Unique returns base+ext, or base-N+ext if taken (case-insensitive).
func (n names) Unique(base, ext string) string { return n.unique(base, ext) }

func (n names) unique(base, ext string) string {
	cand := base + ext
	for i := 2; n[foldKey(cand)]; i++ {
		cand = base + "-" + strconv.Itoa(i) + ext
	}
	n[foldKey(cand)] = true
	return cand
}

// foldKey approximates Unicode case folding: plain ToLower keeps "ϑ" and
// "Θ" apart although case-insensitive file systems treat them as equal
// (found by FuzzSafeName).
func foldKey(s string) string { return strings.ToLower(strings.ToUpper(s)) }

// crlf normalizes line endings to CRLF and ensures a final line break.
func crlf(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
	if !strings.HasSuffix(s, "\r\n") {
		s += "\r\n"
	}
	return s
}

// calendarWriter merges iCalendar objects into one VCALENDAR: every
// component is copied verbatim, VTIMEZONEs only once per TZID.
type calendarWriter struct {
	w     io.Writer
	tzids map[string]bool
	err   error
}

func newCalendarWriter(w io.Writer) *calendarWriter {
	c := &calendarWriter{w: w, tzids: map[string]bool{}}
	c.write("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//caldav-carddav-archiver//export//EN\r\n")
	return c
}

func (c *calendarWriter) write(s string) {
	if c.err == nil {
		_, c.err = io.WriteString(c.w, s)
	}
}

func (c *calendarWriter) add(raw string) error {
	for _, comp := range components(raw) {
		if strings.EqualFold(comp.name, "VTIMEZONE") {
			if c.tzids[comp.tzid] {
				continue
			}
			c.tzids[comp.tzid] = true
		}
		c.write(comp.text)
	}
	return c.err
}

func (c *calendarWriter) close() error {
	c.write("END:VCALENDAR\r\n")
	return c.err
}

type component struct {
	name, tzid, text string
}

// components returns the direct children of the VCALENDAR(s) in raw, each
// as CRLF text. VCALENDAR properties (METHOD, PRODID, ...) are dropped.
func components(raw string) []component {
	var out []component
	var cur *component
	var b strings.Builder
	depth := 0
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		up := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(up, "BEGIN:"):
			depth++
			if depth == 2 {
				cur = &component{name: strings.TrimSpace(line[6:])}
				b.Reset()
			}
		case strings.HasPrefix(up, "END:"):
			if depth == 2 && cur != nil {
				b.WriteString(line + "\r\n")
				cur.text = b.String()
				out = append(out, *cur)
				cur = nil
				depth--
				continue
			}
			depth = max(depth-1, 0)
		}
		if cur != nil {
			b.WriteString(line + "\r\n")
			if depth == 2 && (strings.HasPrefix(up, "TZID:") || strings.HasPrefix(up, "TZID;")) {
				_, v, _ := strings.Cut(line, ":")
				cur.tzid = strings.TrimSpace(v)
			}
		}
	}
	return out
}
