// SPDX-License-Identifier: AGPL-3.0-only

// Package dav is a small read-only CalDAV/CardDAV client: discovery,
// sync-collection (RFC 6578), PROPFIND listings and multiget.
//
// It talks to exactly one origin (scheme+host of the base URL) and refuses
// every redirect or href pointing elsewhere, so credentials never leave the
// configured server. Response sizes and XML depth are capped. Errors and logs
// never contain credentials or the Authorization header.
package dav

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Collection kinds.
const (
	KindCalendar    = "calendar"
	KindAddressBook = "addressbook"
)

// ErrInvalidSyncToken means the server rejected the stored sync token; the
// caller must fall back to a full listing.
var ErrInvalidSyncToken = errors.New("sync token rejected by server")

// ErrTooLarge means a response exceeded the configured size limit.
var ErrTooLarge = errors.New("response exceeds size limit")

// Options configures a Client.
type Options struct {
	BaseURL          string
	Username         string
	Password         string // secret
	TLSSkipVerify    bool
	CAPEM            string
	UserAgent        string
	MaxResponseBytes int64 // per response; default 50 MiB
	MaxResourceBytes int64 // per calendar object / vCard; default 10 MiB
	RequestTimeout   time.Duration
	Logger           *slog.Logger
}

// Client is safe for sequential use; create one per account sync.
type Client struct {
	base *url.URL
	opts Options
	hc   *http.Client
	log  *slog.Logger
}

// Collection is a calendar or address book on the server.
type Collection struct {
	Kind        string
	Href        string
	DisplayName string
	Description string
	Color       string
	Components  []string
	CTag        string
	SyncToken   string
}

// Resource is a member of a collection as seen in a listing.
type Resource struct {
	Href string
	ETag string
}

// Object is a fetched member including its raw data.
type Object struct {
	Href string
	ETag string
	Data []byte
}

// New validates opts and builds the HTTP client.
func New(opts Options) (*Client, error) {
	base, err := url.Parse(opts.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, errors.New("base URL must be an absolute http(s) URL")
	}
	if base.User != nil {
		return nil, errors.New("base URL must not contain credentials")
	}
	if opts.MaxResponseBytes <= 0 {
		opts.MaxResponseBytes = 50 << 20
	}
	if opts.MaxResourceBytes <= 0 {
		opts.MaxResourceBytes = 10 << 20
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 2 * time.Minute
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "caldav-carddav-archiver"
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.TLSSkipVerify {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // explicit per-server opt-in
	}
	if opts.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(opts.CAPEM)) {
			return nil, errors.New("CA PEM contains no certificates")
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	tr.MaxConnsPerHost = 4
	c := &Client{
		base: base,
		opts: opts,
		log:  opts.Logger,
		hc: &http.Client{
			Transport: tr,
			Timeout:   opts.RequestTimeout,
			// Redirects are followed manually (same origin, method preserved).
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if base.Scheme == "http" {
		c.log.Warn("DAV server uses plain http: credentials are sent unencrypted", "host", base.Host)
	}
	return c, nil
}

// resolve turns an href into an absolute URL on the base origin.
func (c *Client) resolve(ref string) (*url.URL, error) {
	r, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return nil, fmt.Errorf("invalid href %q", ref)
	}
	u := c.base.ResolveReference(r)
	if u.Scheme != c.base.Scheme || u.Host != c.base.Host {
		return nil, fmt.Errorf("refusing URL on other origin %s://%s", u.Scheme, u.Host)
	}
	u.User, u.Fragment, u.RawQuery = nil, "", ""
	return u, nil
}

// Canonical returns the canonical path form of href (decoded, then
// re-escaped), so hrefs from different responses compare equal.
// Escaped dot segments ("%2e") only become "." after decoding, so the form
// is recomputed until it is stable (found by FuzzSyncCollection).
func (c *Client) Canonical(href string) (string, error) {
	for range 4 {
		u, err := c.resolve(href)
		if err != nil {
			return "", err
		}
		p := (&url.URL{Path: u.Path}).EscapedPath()
		if p == href {
			break
		}
		href = p
	}
	return href, nil
}

// do performs one request, following up to 5 same-origin redirects with the
// same method and body. The body is read fully, capped at limit bytes.
func (c *Client) do(ctx context.Context, method, href, depth string, body []byte, limit int64) (int, http.Header, []byte, error) {
	var hdr http.Header
	if depth != "" {
		hdr = http.Header{"Depth": {depth}}
	}
	return c.doH(ctx, method, href, hdr, body, limit)
}

// doH is do with extra request headers (Content-Type defaults to XML when a
// body is sent).
func (c *Client) doH(ctx context.Context, method, href string, hdr http.Header, body []byte, limit int64) (int, http.Header, []byte, error) {
	u, err := c.resolve(href)
	if err != nil {
		return 0, nil, nil, err
	}
	for range 6 {
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
		if err != nil {
			return 0, nil, nil, err
		}
		req.SetBasicAuth(c.opts.Username, c.opts.Password)
		req.Header.Set("User-Agent", c.opts.UserAgent)
		if body != nil {
			req.Header.Set("Content-Type", "application/xml; charset=utf-8")
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		resp, err := c.hc.Do(req) //nolint:gosec // URL is restricted to the configured origin by resolve
		if err != nil {
			return 0, nil, nil, fmt.Errorf("%s %s: %w", method, u.Path, scrub(err))
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		c.log.Debug("dav request", "method", method, "path", u.Path, "status", resp.StatusCode, "bytes", len(data))
		if rerr != nil {
			return 0, nil, nil, fmt.Errorf("%s %s: reading body: %w", method, u.Path, rerr)
		}
		if int64(len(data)) > limit {
			return 0, nil, nil, fmt.Errorf("%s %s: %w (%d bytes)", method, u.Path, ErrTooLarge, limit)
		}
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
			http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			next, err := c.resolve(resp.Header.Get("Location"))
			if err != nil {
				return 0, nil, nil, fmt.Errorf("%s %s: redirect: %w", method, u.Path, err)
			}
			u = next
			continue
		}
		return resp.StatusCode, resp.Header, data, nil
	}
	return 0, nil, nil, fmt.Errorf("%s %s: too many redirects", method, u.Path)
}

// scrub drops the URL from *url.Error (it never holds credentials here, but
// the path is already in our own message) and keeps the cause.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (c *Client) multistatus(ctx context.Context, method, href, depth, body string) (*multistatus, int, error) {
	code, _, data, err := c.do(ctx, method, href, depth, []byte(body), c.opts.MaxResponseBytes)
	if err != nil {
		return nil, 0, err
	}
	if code != http.StatusMultiStatus {
		return nil, code, &StatusError{Method: method, Path: href, Code: code, body: data}
	}
	ms, err := parseMultistatus(data)
	if err != nil {
		return nil, code, fmt.Errorf("%s %s: %w", method, href, err)
	}
	return ms, code, nil
}

// StatusError is an unexpected HTTP status.
type StatusError struct {
	Method, Path string
	Code         int
	body         []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: unexpected status %d", e.Method, e.Path, e.Code)
}

const propfindPrincipal = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:r="urn:ietf:params:xml:ns:carddav">
<d:prop><d:current-user-principal/><c:calendar-home-set/><r:addressbook-home-set/></d:prop></d:propfind>`

const propfindCollections = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:r="urn:ietf:params:xml:ns:carddav" xmlns:cs="http://calendarserver.org/ns/" xmlns:a="http://apple.com/ns/ical/">
<d:prop><d:resourcetype/><d:displayname/><c:calendar-description/><r:addressbook-description/><a:calendar-color/><c:supported-calendar-component-set/><cs:getctag/><d:sync-token/></d:prop></d:propfind>`

const propfindETags = `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getetag/></d:prop></d:propfind>`

// Discover finds all archivable calendars (VEVENT or VTODO) and address
// books. principalURL overrides the well-known discovery when non-empty.
func (c *Client) Discover(ctx context.Context, principalURL string) ([]Collection, error) {
	calHomes, cardHomes, err := c.Homes(ctx, principalURL)
	if err != nil {
		return nil, err
	}
	var out []Collection
	seen := map[string]bool{}
	for _, homes := range [][]string{calHomes, cardHomes} {
		for _, home := range homes {
			cols, err := c.listCollections(ctx, home)
			if err != nil {
				return nil, err
			}
			for _, col := range cols {
				if !seen[col.Href] {
					seen[col.Href] = true
					out = append(out, col)
				}
			}
		}
	}
	return out, nil
}

// Homes returns the canonical calendar and address book home sets of the
// logged-in user (principalURL overrides the well-known discovery).
func (c *Client) Homes(ctx context.Context, principalURL string) (cal, card []string, err error) {
	starts := []string{"/.well-known/caldav", "/.well-known/carddav", c.base.Path}
	if principalURL != "" {
		starts = []string{principalURL}
	}
	calHomes, cardHomes := map[string]bool{}, map[string]bool{}
	var firstErr error
	seenPrincipal := map[string]bool{}
	for _, start := range starts {
		principal, cal, card, err := c.findPrincipal(ctx, start)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if principal != "" && !seenPrincipal[principal] {
			seenPrincipal[principal] = true
			_, pcal, pcard, err := c.findPrincipal(ctx, principal)
			if err == nil {
				cal, card = append(cal, pcal...), append(card, pcard...)
			}
		}
		for _, h := range cal {
			calHomes[h] = true
		}
		for _, h := range card {
			cardHomes[h] = true
		}
		if len(calHomes) > 0 && len(cardHomes) > 0 {
			break
		}
	}
	if len(calHomes)+len(cardHomes) == 0 {
		if firstErr != nil {
			return nil, nil, fmt.Errorf("discovery failed: %w", firstErr)
		}
		return nil, nil, errors.New("discovery failed: no calendar or address book home found")
	}
	return slices.Sorted(maps.Keys(calHomes)), slices.Sorted(maps.Keys(cardHomes)), nil
}

// findPrincipal returns the current-user-principal and any home sets found at href.
func (c *Client) findPrincipal(ctx context.Context, href string) (principal string, cal, card []string, err error) {
	ms, _, err := c.multistatus(ctx, "PROPFIND", href, "0", propfindPrincipal)
	if err != nil {
		return "", nil, nil, err
	}
	for _, r := range ms.Responses {
		p, ok := r.okProp()
		if !ok {
			continue
		}
		for _, h := range p.CurrentUserPrincipal.Hrefs {
			if principal, err = c.Canonical(h); err != nil {
				return "", nil, nil, err
			}
		}
		for _, h := range p.CalendarHomeSet.Hrefs {
			ch, err := c.Canonical(h)
			if err != nil {
				return "", nil, nil, err
			}
			cal = append(cal, ch)
		}
		for _, h := range p.AddressbookHomeSet.Hrefs {
			ch, err := c.Canonical(h)
			if err != nil {
				return "", nil, nil, err
			}
			card = append(card, ch)
		}
	}
	return principal, cal, card, nil
}

func (c *Client) listCollections(ctx context.Context, home string) ([]Collection, error) {
	ms, _, err := c.multistatus(ctx, "PROPFIND", home, "1", propfindCollections)
	if err != nil {
		return nil, err
	}
	var out []Collection
	for _, r := range ms.Responses {
		p, ok := r.okProp()
		if !ok {
			continue
		}
		href, err := c.Canonical(r.Href)
		if err != nil {
			return nil, err
		}
		if col, ok := classify(href, p); ok {
			out = append(out, col)
		}
	}
	return out, nil
}

// classify decides whether a PROPFIND entry is an archivable collection.
func classify(href string, p prop) (Collection, bool) {
	rt := p.ResourceType
	col := Collection{
		Href: href, DisplayName: p.DisplayName, Color: p.Color,
		CTag: strings.TrimSpace(p.CTag), SyncToken: strings.TrimSpace(p.SyncToken),
	}
	switch {
	// SOGo (mailcow) marks the personal calendar as calendar AND schedule-outbox.
	case (rt.has(nsCalDAV, "schedule-inbox") || rt.has(nsCalDAV, "schedule-outbox")) && !rt.has(nsCalDAV, "calendar"),
		rt.has(nsCS, "notification"), rt.has(nsCS, "subscribed"):
		return col, false
	case rt.has(nsCalDAV, "calendar"):
		col.Kind, col.Description = KindCalendar, p.CalendarDescription
		if p.SupportedComponents == nil {
			col.Components = []string{"VEVENT", "VTODO"} // RFC 4791: absent means all
		}
		archivable := p.SupportedComponents == nil
		if p.SupportedComponents != nil {
			for _, cp := range p.SupportedComponents.Comps {
				name := strings.ToUpper(cp.Name)
				col.Components = append(col.Components, name)
				archivable = archivable || name == "VEVENT" || name == "VTODO"
			}
		}
		return col, archivable
	case rt.has(nsCardav, "addressbook"):
		col.Kind, col.Description = KindAddressBook, p.AddressbookDescr
		return col, true
	}
	return col, false
}

// SyncResult is the outcome of a sync-collection report.
type SyncResult struct {
	Changed []Resource
	Deleted []string
	Token   string
}

// SyncCollection runs an RFC 6578 sync-collection report (sync-level 1)
// starting at token ("" = initial). Truncated results (507) are continued
// with the returned token until complete.
func (c *Client) SyncCollection(ctx context.Context, href, token string) (*SyncResult, error) {
	self, err := c.Canonical(href)
	if err != nil {
		return nil, err
	}
	state := map[string]*Resource{} // nil value = deleted
	var order []string
	for round := 0; ; round++ {
		if round >= 100 {
			return nil, errors.New("sync-collection: too many truncated rounds")
		}
		body := `<?xml version="1.0" encoding="utf-8"?>
<d:sync-collection xmlns:d="DAV:"><d:sync-token>` + xmlEscape(token) +
			`</d:sync-token><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
		ms, code, err := c.multistatus(ctx, "REPORT", self, "1", body)
		if err != nil {
			var se *StatusError
			if token != "" && errors.As(err, &se) && (code == 403 || code == 409) &&
				bytes.Contains(se.body, []byte("valid-sync-token")) {
				return nil, ErrInvalidSyncToken
			}
			return nil, err
		}
		truncated := false
		for _, r := range ms.Responses {
			h, err := c.Canonical(r.Href)
			if err != nil {
				return nil, err
			}
			if h == self {
				truncated = truncated || statusCode(r.Status) == http.StatusInsufficientStorage
				continue
			}
			if _, ok := state[h]; !ok {
				order = append(order, h)
			}
			if r.gone() {
				state[h] = nil
				continue
			}
			p, _ := r.okProp()
			state[h] = &Resource{Href: h, ETag: strings.TrimSpace(p.ETag)}
		}
		if ms.SyncToken == "" {
			return nil, errors.New("sync-collection: response has no sync-token")
		}
		token = ms.SyncToken
		if !truncated {
			break
		}
	}
	res := &SyncResult{Token: token}
	for _, h := range order {
		if r := state[h]; r != nil {
			res.Changed = append(res.Changed, *r)
		} else {
			res.Deleted = append(res.Deleted, h)
		}
	}
	return res, nil
}

// List returns all member resources (non-collections) of a collection with
// their ETags (PROPFIND Depth 1).
func (c *Client) List(ctx context.Context, href string) ([]Resource, error) {
	self, err := c.Canonical(href)
	if err != nil {
		return nil, err
	}
	ms, _, err := c.multistatus(ctx, "PROPFIND", self, "1", propfindETags)
	if err != nil {
		return nil, err
	}
	var out []Resource
	for _, r := range ms.Responses {
		h, err := c.Canonical(r.Href)
		if err != nil {
			return nil, err
		}
		p, ok := r.okProp()
		if h == self || !ok || p.ResourceType.has(nsDAV, "collection") {
			continue
		}
		out = append(out, Resource{Href: h, ETag: strings.TrimSpace(p.ETag)})
	}
	return out, nil
}

// FetchResult holds fetched objects, hrefs the server reports as gone, and
// per-resource failures (e.g. over the size limit).
type FetchResult struct {
	Objects  []Object
	NotFound []string
	Failed   map[string]error
}

// MultigetBatch is the number of hrefs per multiget request.
const MultigetBatch = 100

// Fetch downloads hrefs of a collection via calendar-/addressbook-multiget in
// batches, falling back to individual GETs when multiget fails.
func (c *Client) Fetch(ctx context.Context, kind, collection string, hrefList []string) (*FetchResult, error) {
	res := &FetchResult{Failed: map[string]error{}}
	for start := 0; start < len(hrefList); start += MultigetBatch {
		batch := hrefList[start:min(start+MultigetBatch, len(hrefList))]
		if err := c.multiget(ctx, kind, collection, batch, res); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			c.log.Warn("multiget failed, falling back to GET", "collection", collection, "err", err)
			for _, h := range batch {
				if err := c.get(ctx, h, res); err != nil {
					return nil, err
				}
			}
		}
	}
	return res, nil
}

func (c *Client) multiget(ctx context.Context, kind, collection string, batch []string, res *FetchResult) error {
	var b strings.Builder
	if kind == KindCalendar {
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/><c:calendar-data/></d:prop>`)
	} else {
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><r:addressbook-multiget xmlns:d="DAV:" xmlns:r="urn:ietf:params:xml:ns:carddav"><d:prop><d:getetag/><r:address-data/></d:prop>`)
	}
	for _, h := range batch {
		b.WriteString("<d:href>" + xmlEscape(h) + "</d:href>")
	}
	if kind == KindCalendar {
		b.WriteString("</c:calendar-multiget>")
	} else {
		b.WriteString("</r:addressbook-multiget>")
	}
	ms, _, err := c.multistatus(ctx, "REPORT", collection, "1", b.String())
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, h := range batch {
		want[h] = true
	}
	var got []Object
	var gone []string
	for _, r := range ms.Responses {
		h, err := c.Canonical(r.Href)
		if err != nil || !want[h] {
			continue
		}
		if r.gone() {
			gone = append(gone, h)
			delete(want, h)
			continue
		}
		p, ok := r.okProp()
		data := p.CalendarData
		if kind != KindCalendar {
			data = p.AddressData
		}
		if !ok || data == "" {
			continue // left in want -> retried via GET below
		}
		delete(want, h)
		got = append(got, Object{Href: h, ETag: strings.TrimSpace(p.ETag), Data: restoreCRLF(data)})
	}
	for _, o := range got {
		c.addObject(o, res)
	}
	res.NotFound = append(res.NotFound, gone...)
	for h := range want { // server skipped these: fetch individually
		if err := c.get(ctx, h, res); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) addObject(o Object, res *FetchResult) {
	if int64(len(o.Data)) > c.opts.MaxResourceBytes {
		res.Failed[o.Href] = fmt.Errorf("%s: %w (%d bytes)", o.Href, ErrTooLarge, c.opts.MaxResourceBytes)
		return
	}
	res.Objects = append(res.Objects, o)
}

func (c *Client) get(ctx context.Context, href string, res *FetchResult) error {
	code, hdr, data, err := c.do(ctx, http.MethodGet, href, "", nil, c.opts.MaxResourceBytes)
	switch {
	case errors.Is(err, ErrTooLarge):
		res.Failed[href] = err
		return nil
	case err != nil:
		return err
	case code == http.StatusNotFound || code == http.StatusGone:
		res.NotFound = append(res.NotFound, href)
	case code == http.StatusOK:
		c.addObject(Object{Href: href, ETag: strings.TrimSpace(hdr.Get("ETag")), Data: data}, res)
	default:
		res.Failed[href] = &StatusError{Method: http.MethodGet, Path: href, Code: code}
	}
	return nil
}

// restoreCRLF undoes XML end-of-line normalization: iCalendar and vCard
// require CRLF, but XML parsers turn a literal CRLF into LF. If the server
// escaped CR (&#13;) the data already has CRs and is left untouched. This
// keeps the archived bytes and their SHA-256 identical to a plain GET.
func restoreCRLF(s string) []byte {
	if strings.Contains(s, "\r") {
		return []byte(s)
	}
	return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
}
