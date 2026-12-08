// SPDX-License-Identifier: AGPL-3.0-only

package dav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Writer is the package's only write path (used by restore). It can create
// a new collection directly below a discovered home set (MKCALENDAR or
// extended MKCOL) and store new members in collections it created, always
// with If-None-Match: *. Some servers ignore that header (SOGo 5.12
// overwrites), so the real guarantee is that it only writes into collections
// it created itself and the planner gives every member a unique name. It has no
// DELETE, PROPPATCH or unconditional PUT, and every URL is derived from the
// discovered homes, never taken from user input.
type Writer struct {
	c     *Client
	homes map[string][]string // kind -> canonical home hrefs
	mu    sync.Mutex          // owned: a collection may be created while PUTs run
	owned map[string]string   // created collection href -> kind
}

func (w *Writer) own(href, kind string) {
	w.mu.Lock()
	w.owned[href] = kind
	w.mu.Unlock()
}

func (w *Writer) kindOf(href string) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	k, ok := w.owned[href]
	return k, ok
}

// ErrCollectionExists means the target URL of a new collection is taken (405).
var ErrCollectionExists = errors.New("a collection with this name already exists on the server")

// WriteError is an unsuccessful MKCALENDAR/MKCOL/PUT; Condition is the
// precondition element reported by the server (e.g. "no-uid-conflict").
type WriteError struct {
	Method, Path string
	Code         int
	Condition    string
}

func (e *WriteError) Error() string {
	s := fmt.Sprintf("%s %s: status %d", e.Method, e.Path, e.Code)
	if e.Condition != "" {
		s += " (" + e.Condition + ")"
	}
	return s
}

// UIDConflict reports whether err is a UID uniqueness violation
// (CalDAV/CardDAV no-uid-conflict, or SOGo's 409 "UID already in use").
func UIDConflict(err error) bool {
	var we *WriteError
	return errors.As(err, &we) && we.Condition == "no-uid-conflict"
}

// NewWriter discovers the home sets of the logged-in user.
func (c *Client) NewWriter(ctx context.Context, principalURL string) (*Writer, error) {
	cal, card, err := c.Homes(ctx, principalURL)
	if err != nil {
		return nil, err
	}
	return &Writer{c: c, homes: map[string][]string{KindCalendar: cal, KindAddressBook: card}, owned: map[string]string{}}, nil
}

// Homes returns the discovered home sets of kind.
func (w *Writer) Homes(kind string) []string { return w.homes[kind] }

// segmentRE is the only accepted form of a new collection's path segment.
var segmentRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)

// CollectionProps are the properties of a new collection.
type CollectionProps struct {
	DisplayName string
	Description string
	Components  []string // calendars: e.g. VEVENT, VTODO (empty = server default)
}

func (w *Writer) home(kind string) (string, error) {
	h := w.homes[kind]
	if len(h) == 0 {
		return "", fmt.Errorf("the server reported no %s home for this login", kind)
	}
	return h[0], nil
}

// CreateCollection creates the collection <home>/<segment>/ and returns its
// canonical href. A taken URL yields ErrCollectionExists (nothing is reused).
func (w *Writer) CreateCollection(ctx context.Context, kind, segment string, p CollectionProps) (string, error) {
	if !segmentRE.MatchString(segment) {
		return "", fmt.Errorf("invalid collection segment %q", segment)
	}
	home, err := w.home(kind)
	if err != nil {
		return "", err
	}
	href, err := w.c.Canonical(strings.TrimRight(home, "/") + "/" + segment + "/")
	if err != nil {
		return "", err
	}
	method, body := "MKCOL", mkcolBody(p)
	if kind == KindCalendar {
		method, body = "MKCALENDAR", mkcalendarBody(p)
	}
	code, _, data, err := w.c.doH(ctx, method, href, nil, []byte(body), 1<<20)
	if err != nil {
		return "", err
	}
	switch code {
	case http.StatusCreated, http.StatusOK:
		w.own(href, kind)
		return href, nil
	case http.StatusMethodNotAllowed:
		return "", ErrCollectionExists
	}
	return "", &WriteError{Method: method, Path: href, Code: code, Condition: condition(code, data)}
}

// Reclaim marks <home>/<segment>/ as created by this writer without asking
// the server. Only for a resumed job whose href was recorded after the
// server confirmed the creation; it must equal href (SOGo drops the
// addressbook-description of extended MKCOL, so Adopt cannot be used there).
func (w *Writer) Reclaim(kind, segment, href string) error {
	home, err := w.home(kind)
	if err != nil {
		return err
	}
	if !segmentRE.MatchString(segment) {
		return errors.New("invalid reclaim request")
	}
	want, err := w.c.Canonical(strings.TrimRight(home, "/") + "/" + segment + "/")
	if err != nil {
		return err
	}
	if got, err := w.c.Canonical(href); err != nil || got != want {
		return fmt.Errorf("recorded collection %q is not %q", href, want)
	}
	w.own(want, kind)
	return nil
}

// Adopt accepts an existing collection as created by this restore, but only
// if its description carries marker (used when resuming a job whose creation
// request was sent but whose result was lost).
func (w *Writer) Adopt(ctx context.Context, kind, segment, marker string) (string, error) {
	home, err := w.home(kind)
	if err != nil {
		return "", err
	}
	if !segmentRE.MatchString(segment) || marker == "" {
		return "", errors.New("invalid adopt request")
	}
	href, err := w.c.Canonical(strings.TrimRight(home, "/") + "/" + segment + "/")
	if err != nil {
		return "", err
	}
	ms, _, err := w.c.multistatus(ctx, "PROPFIND", href, "0", propfindCollections)
	if err != nil {
		return "", err
	}
	for _, r := range ms.Responses {
		if p, ok := r.okProp(); ok && strings.Contains(p.CalendarDescription+p.AddressbookDescr, marker) {
			w.own(href, kind)
			return href, nil
		}
	}
	return "", ErrCollectionExists
}

// nameRE: resource names are produced by the restore planner; anything
// that could escape the collection is refused here as a second line.
func validName(n string) bool {
	return n != "" && n != "." && n != ".." && len(n) <= 200 && !strings.ContainsAny(n, "/\\\x00\r\n")
}

// Put stores data as a new member name of a collection this writer created,
// with If-None-Match: * (412 if the name is taken; SOGo overwrites instead,
// which can only hit this restore's own earlier write). It returns the ETag.
func (w *Writer) Put(ctx context.Context, collection, name string, data []byte) (string, error) {
	kind, ok := w.kindOf(collection)
	if !ok {
		return "", errors.New("refusing to write into a collection not created by this restore")
	}
	if !validName(name) {
		return "", fmt.Errorf("invalid resource name %q", name)
	}
	ctype := "text/calendar; charset=utf-8"
	if kind == KindAddressBook {
		ctype = "text/vcard; charset=utf-8"
	}
	href := collection + url.PathEscape(name)
	hdr := http.Header{"If-None-Match": {"*"}, "Content-Type": {ctype}}
	code, h, body, err := w.c.doH(ctx, http.MethodPut, href, hdr, data, 1<<20)
	if err != nil {
		return "", err
	}
	if code == http.StatusCreated || code == http.StatusNoContent || code == http.StatusOK {
		return strings.TrimSpace(h.Get("ETag")), nil
	}
	return "", &WriteError{Method: http.MethodPut, Path: href, Code: code, Condition: condition(code, body)}
}

// Get reads back a member of a collection this writer created (verification).
func (w *Writer) Get(ctx context.Context, collection, name string) ([]byte, error) {
	if _, ok := w.kindOf(collection); !ok || !validName(name) {
		return nil, errors.New("invalid read-back request")
	}
	code, _, data, err := w.c.do(ctx, http.MethodGet, collection+url.PathEscape(name), "", nil, w.c.opts.MaxResourceBytes)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, &StatusError{Method: http.MethodGet, Path: collection + name, Code: code}
	}
	return data, nil
}

// condition extracts the precondition element name from a DAV:error body.
// SOGo answers a duplicate event UID with 409 and a plain text message.
func condition(code int, body []byte) string {
	d := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	for depth < maxXMLDepth {
		tok, err := d.RawToken()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth == 2 {
				return t.Name.Local
			}
		case xml.EndElement:
			depth--
		case xml.Directive:
			return ""
		}
	}
	if code == http.StatusConflict && bytes.Contains(bytes.ToLower(body), []byte("uid already in use")) {
		return "no-uid-conflict"
	}
	return ""
}

func mkcalendarBody(p CollectionProps) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><C:mkcalendar xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:set><D:prop>`)
	b.WriteString(`<D:displayname>` + xmlEscape(p.DisplayName) + `</D:displayname>`)
	if p.Description != "" {
		b.WriteString(`<C:calendar-description>` + xmlEscape(p.Description) + `</C:calendar-description>`)
	}
	if len(p.Components) > 0 {
		b.WriteString(`<C:supported-calendar-component-set>`)
		for _, c := range p.Components {
			b.WriteString(`<C:comp name="` + xmlEscape(c) + `"/>`)
		}
		b.WriteString(`</C:supported-calendar-component-set>`)
	}
	b.WriteString(`</D:prop></D:set></C:mkcalendar>`)
	return b.String()
}

func mkcolBody(p CollectionProps) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:mkcol xmlns:D="DAV:" xmlns:R="urn:ietf:params:xml:ns:carddav"><D:set><D:prop>`)
	b.WriteString(`<D:resourcetype><D:collection/><R:addressbook/></D:resourcetype>`)
	b.WriteString(`<D:displayname>` + xmlEscape(p.DisplayName) + `</D:displayname>`)
	if p.Description != "" {
		b.WriteString(`<R:addressbook-description>` + xmlEscape(p.Description) + `</R:addressbook-description>`)
	}
	b.WriteString(`</D:prop></D:set></D:mkcol>`)
	return b.String()
}

const propfindPrivileges = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:current-user-privilege-set/></d:prop></d:propfind>`

// Privileges returns the local names of the current user's privileges on
// href (RFC 3744 current-user-privilege-set), e.g. "all", "bind", "write".
func (c *Client) Privileges(ctx context.Context, href string) ([]string, error) {
	ms, _, err := c.multistatus(ctx, "PROPFIND", href, "0", propfindPrivileges)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range ms.Responses {
		p, ok := r.okProp()
		if !ok || p.Privileges == nil {
			continue
		}
		for _, pr := range p.Privileges.Privileges {
			for _, e := range pr.Elems {
				if !slices.Contains(out, e.XMLName.Local) {
					out = append(out, e.XMLName.Local)
				}
			}
		}
	}
	return out, nil
}
