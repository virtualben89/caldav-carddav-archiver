// SPDX-License-Identifier: AGPL-3.0-only

// Package davtest provides an in-memory CalDAV/CardDAV server for tests. It
// implements just enough of the protocol for the archiver client: well-known
// redirect, principal discovery, PROPFIND listings, sync-collection with
// numeric tokens (plus invalidation and truncation), multiget and GET.
package davtest

import (
	"crypto/subtle"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Server is a fake DAV server. Zero-value knobs mean "behave normally".
type Server struct {
	*httptest.Server
	User, Pass string

	mu          sync.Mutex
	seq         int
	minToken    int // tokens below this are rejected (valid-sync-token)
	cols        map[string]*Collection
	log         []change
	Requests    []string // "METHOD path" of every request
	FailMulti   bool     // multiget returns 500
	SyncPage    int      // >0: truncate sync-collection results to this many (507)
	NoSyncToken bool     // collections expose no sync-token (forces ctag/etag path)

	// Write support (restore). Every non-read request is logged in Writes.
	Writes      []Write
	ReadOnly    bool // MKCALENDAR/MKCOL/PUT answer 403, privileges are read-only
	SOGo        bool // duplicate UID: 409 "Event UID already in use." instead of 403 no-uid-conflict; If-None-Match is ignored (overwrites, as SOGo 5.12)
	PutFailures int  // the next N PUTs answer 503
	// OneComponent: MKCALENDAR with more than one component and PUT of a
	// component the calendar does not list answer 403 supported-calendar-component.
	OneComponent bool
	// FirstComponentOnly: MKCALENDAR succeeds but keeps only the first
	// component; PUTs of other components get 403 supported-calendar-component.
	FirstComponentOnly bool
}

func refuseComponent(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:supported-calendar-component/></D:error>`)
}

// Write is a logged state-changing request.
type Write struct {
	Method, Path string
	Header       http.Header
	Body         string
}

// Collection is a calendar or address book in the fake server.
type Collection struct {
	Href  string
	Kind  string // calendar or addressbook
	Name  string
	Desc  string
	Comps []string // calendar components
	Extra string   // extra resourcetype XML, e.g. `<C:schedule-inbox/>`
	items map[string]item
	ctag  int
}

type item struct {
	data string
	etag string
}

type change struct {
	seq     int
	col     string
	href    string
	deleted bool
}

// New starts a server with the given credentials.
func New(user, pass string) *Server {
	s := &Server{User: user, Pass: pass, cols: map[string]*Collection{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// AddCollection registers a collection (href must end in "/").
func (s *Server) AddCollection(c *Collection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.items = map[string]item{}
	s.cols[c.Href] = c
}

// RemoveCollection drops a collection entirely.
func (s *Server) RemoveCollection(href string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cols, href)
}

// Put creates or replaces a member; name is relative to the collection.
func (s *Server) Put(col, name, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(col, name, data)
}

// Get returns a member's data ("" if missing).
func (s *Server) Get(col, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cols[col]; c != nil {
		return c.items[col+name].data
	}
	return ""
}

// Members returns the member hrefs of a collection (sorted).
func (s *Server) Members(col string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.cols[col]; c != nil {
		return sortedKeys(c.items)
	}
	return nil
}

// Collection returns a copy of a collection's metadata (nil if missing).
func (s *Server) Collection(href string) *Collection {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cols[href]
	if c == nil {
		return nil
	}
	cp := *c
	cp.items = nil
	return &cp
}

// WriteLog returns a copy of the logged writes.
func (s *Server) WriteLog() []Write {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Write(nil), s.Writes...)
}

func (s *Server) put(col, name, data string) {
	s.seq++
	c := s.cols[col]
	c.items[col+name] = item{data: data, etag: fmt.Sprintf(`"e%d"`, s.seq)}
	c.ctag = s.seq
	s.log = append(s.log, change{s.seq, col, col + name, false})
}

// Delete removes a member.
func (s *Server) Delete(col, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	c := s.cols[col]
	delete(c.items, col+name)
	c.ctag = s.seq
	s.log = append(s.log, change{s.seq, col, col + name, true})
}

// InvalidateTokens makes all previously issued sync tokens invalid.
func (s *Server) InvalidateTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.minToken = s.seq
}

// ResetRequests clears the request log.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests = nil
}

// CountRequests counts logged requests with the given prefix ("REPORT /x").
func (s *Server) CountRequests(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.Requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests = append(s.Requests, r.Method+" "+r.URL.Path)
	u, p, ok := r.BasicAuth()
	if !ok || subtle.ConstantTimeCompare([]byte(u+":"+p), []byte(s.User+":"+s.Pass)) != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	path := r.URL.Path
	switch r.Method {
	case "PROPFIND", "REPORT", http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		s.Writes = append(s.Writes, Write{Method: r.Method, Path: path, Header: r.Header.Clone(), Body: string(body)})
	}
	switch {
	case r.Method == "PROPFIND" && strings.Contains(string(body), "current-user-privilege-set"):
		priv := `<D:privilege><D:all/></D:privilege><D:privilege><D:bind/></D:privilege><D:privilege><D:write/></D:privilege>`
		if s.ReadOnly {
			priv = `<D:privilege><D:read/></D:privilege>`
		}
		s.multistatus(w, `<D:response><D:href>`+path+`</D:href><D:propstat><D:prop><D:current-user-privilege-set>`+priv+
			`</D:current-user-privilege-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, "")
	case r.Method == "MKCALENDAR" || r.Method == "MKCOL":
		s.mkcol(w, r.Method, path, body)
	case r.Method == http.MethodPut:
		s.putReq(w, r, path, string(body))
	case r.Method == "PROPFIND" && r.Header.Get("Depth") == "0" && s.cols[path] != nil:
		s.multistatus(w, s.colEntry(path, s.cols[path]), "")
	case strings.HasPrefix(path, "/.well-known/"):
		http.Redirect(w, r, "/dav/", http.StatusMovedPermanently)
	case r.Method == "PROPFIND" && (path == "/dav/" || path == "/dav/principal/" || strings.HasPrefix(path, "/SOGo/dav/")):
		// /SOGo/dav/<user>/ mimics the Mailcow (SOGo) principal hint.
		s.multistatus(w, `<D:response><D:href>`+path+`</D:href><D:propstat><D:prop>
<D:current-user-principal><D:href>/dav/principal/</D:href></D:current-user-principal>
<C:calendar-home-set><D:href>/dav/cal/</D:href></C:calendar-home-set>
<R:addressbook-home-set><D:href>http://`+r.Host+`/dav/card/</D:href></R:addressbook-home-set>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, "")
	case r.Method == "PROPFIND" && (path == "/dav/cal/" || path == "/dav/card/"):
		s.listHome(w, path)
	case r.Method == "PROPFIND" && s.cols[path] != nil:
		s.listCollection(w, s.cols[path])
	case r.Method == "REPORT" && s.cols[path] != nil:
		s.report(w, s.cols[path], body)
	case r.Method == http.MethodGet:
		for _, c := range s.cols {
			if it, ok := c.items[path]; ok {
				w.Header().Set("ETag", it.etag)
				_, _ = io.WriteString(w, it.data)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

func (s *Server) multistatus(w http.ResponseWriter, inner, token string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?> `+ //nolint:gosec // test server, XML response
		`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:R="urn:ietf:params:xml:ns:carddav" xmlns:CS="http://calendarserver.org/ns/" xmlns:A="http://apple.com/ns/ical/">`+inner)
	if token != "" {
		_, _ = io.WriteString(w, "<D:sync-token>"+token+"</D:sync-token>")
	}
	_, _ = io.WriteString(w, "</D:multistatus>")
}

func (s *Server) listHome(w http.ResponseWriter, home string) {
	var b strings.Builder
	b.WriteString(`<D:response><D:href>` + home + `</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	for _, href := range s.sortedCols() {
		if strings.HasPrefix(href, home) {
			b.WriteString(s.colEntry(href, s.cols[href]))
		}
	}
	s.multistatus(w, b.String(), "")
}

func (s *Server) colEntry(href string, c *Collection) string {
	rt := `<R:addressbook/>`
	comps, desc := "", ""
	if c.Kind == "calendar" {
		rt = `<C:calendar/>`
		comps = "<C:supported-calendar-component-set>"
		for _, comp := range c.Comps {
			comps += `<C:comp name="` + comp + `"/>`
		}
		comps += "</C:supported-calendar-component-set>"
		if c.Desc != "" {
			desc = "<C:calendar-description>" + xmlText(c.Desc) + "</C:calendar-description>"
		}
	} else if c.Desc != "" {
		desc = "<R:addressbook-description>" + xmlText(c.Desc) + "</R:addressbook-description>"
	}
	token := ""
	if !s.NoSyncToken {
		token = "<D:sync-token>" + strconv.Itoa(s.seq) + "</D:sync-token>"
	}
	return fmt.Sprintf(`<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype><D:collection/>%s%s</D:resourcetype><D:displayname>%s</D:displayname>%s%s<CS:getctag>ctag-%d</CS:getctag>%s</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat><D:propstat><D:prop><A:calendar-color/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`,
		href, rt, c.Extra, xmlText(c.Name), desc, comps, c.ctag, token)
}

type mkBody struct {
	Set struct {
		Prop struct {
			ResourceType struct {
				Inner string `xml:",innerxml"`
			} `xml:"DAV: resourcetype"`
			DisplayName string `xml:"DAV: displayname"`
			CalDesc     string `xml:"urn:ietf:params:xml:ns:caldav calendar-description"`
			CardDesc    string `xml:"urn:ietf:params:xml:ns:carddav addressbook-description"`
			Comps       []struct {
				Name string `xml:"name,attr"`
			} `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set>comp"`
		} `xml:"DAV: prop"`
	} `xml:"DAV: set"`
}

// mkcol handles MKCALENDAR (RFC 4791) below /dav/cal/ and extended MKCOL
// (RFC 5689) with an addressbook resourcetype below /dav/card/.
func (s *Server) mkcol(w http.ResponseWriter, method, path string, body []byte) {
	if s.ReadOnly {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if s.cols[path] != nil || !strings.HasSuffix(path, "/") {
		http.Error(w, "exists", http.StatusMethodNotAllowed)
		return
	}
	var mb mkBody
	if err := xml.Unmarshal(body, &mb); err != nil {
		http.Error(w, "bad xml", http.StatusBadRequest)
		return
	}
	c := &Collection{Href: path, Name: mb.Set.Prop.DisplayName}
	switch {
	case method == "MKCALENDAR" && strings.HasPrefix(path, "/dav/cal/"):
		c.Kind, c.Desc = "calendar", mb.Set.Prop.CalDesc
		for _, x := range mb.Set.Prop.Comps {
			c.Comps = append(c.Comps, x.Name)
		}
		if s.OneComponent && len(c.Comps) > 1 {
			refuseComponent(w)
			return
		}
		if s.FirstComponentOnly && len(c.Comps) > 1 {
			c.Comps = c.Comps[:1]
		}
	case method == "MKCOL" && strings.HasPrefix(path, "/dav/card/") && strings.Contains(mb.Set.Prop.ResourceType.Inner, "addressbook"):
		c.Kind, c.Desc = "addressbook", mb.Set.Prop.CardDesc
		if s.SOGo { // SOGo 5.12 keeps neither displayname nor description of an extended MKCOL
			c.Name, c.Desc = path, ""
		}
	default:
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	c.items = map[string]item{}
	s.cols[path] = c
	w.WriteHeader(http.StatusCreated)
}

// putReq stores a member with If-None-Match / UID uniqueness checks.
func (s *Server) putReq(w http.ResponseWriter, r *http.Request, path, data string) {
	col := path[:strings.LastIndex(path, "/")+1]
	c := s.cols[col]
	switch {
	case s.ReadOnly:
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case s.PutFailures > 0:
		s.PutFailures--
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	case c == nil:
		http.Error(w, "no collection", http.StatusConflict)
		return
	}
	if _, exists := c.items[path]; exists && r.Header.Get("If-None-Match") == "*" && !s.SOGo {
		http.Error(w, "exists", http.StatusPreconditionFailed)
		return
	}
	if (s.OneComponent || s.FirstComponentOnly) && c.Kind == "calendar" && len(c.Comps) > 0 {
		ok := false
		for _, comp := range c.Comps {
			ok = ok || strings.Contains(data, "BEGIN:"+comp+"\r\n")
		}
		if !ok {
			refuseComponent(w)
			return
		}
	}
	uid := ""
	for _, l := range strings.Split(data, "\n") {
		if strings.HasPrefix(l, "UID:") {
			uid = strings.TrimSpace(l[4:])
			break
		}
	}
	for h, it := range c.items {
		if h != path && uid != "" && strings.Contains(it.data, "UID:"+uid+"\r\n") {
			if s.SOGo {
				http.Error(w, "Event UID already in use.", http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:no-uid-conflict><D:href>`+xmlText(h)+`</D:href></C:no-uid-conflict></D:error>`)
			return
		}
	}
	s.put(col, path[len(col):], data)
	w.Header().Set("ETag", c.items[path].etag)
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) listCollection(w http.ResponseWriter, c *Collection) {
	var b strings.Builder
	b.WriteString(`<D:response><D:href>` + c.Href + `</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	for _, h := range sortedKeys(c.items) {
		fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype/><D:getetag>%s</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
			h, xmlText(c.items[h].etag))
	}
	s.multistatus(w, b.String(), "")
}

type reportBody struct {
	XMLName   xml.Name
	SyncToken string   `xml:"DAV: sync-token"`
	Hrefs     []string `xml:"DAV: href"`
}

func (s *Server) report(w http.ResponseWriter, c *Collection, body []byte) {
	var rb reportBody
	if err := xml.Unmarshal(body, &rb); err != nil {
		http.Error(w, "bad xml", http.StatusBadRequest)
		return
	}
	switch rb.XMLName.Local {
	case "sync-collection":
		s.syncCollection(w, c, rb.SyncToken)
	case "calendar-multiget", "addressbook-multiget":
		if s.FailMulti {
			http.Error(w, "multiget broken", http.StatusInternalServerError)
			return
		}
		tag := "C:calendar-data"
		if c.Kind == "addressbook" {
			tag = "R:address-data"
		}
		var b strings.Builder
		for _, h := range rb.Hrefs {
			if it, ok := c.items[h]; ok {
				fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:getetag>%s</D:getetag><%s>%s</%s></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
					h, xmlText(it.etag), tag, xmlText(it.data), tag)
			} else {
				fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>`, h)
			}
		}
		s.multistatus(w, b.String(), "")
	default:
		http.Error(w, "unsupported report", http.StatusForbidden)
	}
}

func (s *Server) syncCollection(w http.ResponseWriter, c *Collection, token string) {
	since := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < s.minToken || n > s.seq {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:"><D:valid-sync-token/></D:error>`)
			return
		}
		since = n
	}
	// Latest change per href after `since`, in sequence order.
	latest := map[string]change{}
	for _, ch := range s.log {
		if ch.col == c.Href && ch.seq > since {
			latest[ch.href] = ch
		}
	}
	changes := make([]change, 0, len(latest))
	for _, ch := range latest {
		if token == "" && ch.deleted {
			continue // initial sync lists only existing members
		}
		changes = append(changes, ch)
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].seq < changes[j].seq })
	newToken := s.seq
	var b strings.Builder
	if s.SyncPage > 0 && len(changes) > s.SyncPage {
		changes = changes[:s.SyncPage]
		newToken = changes[len(changes)-1].seq
		fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:status>HTTP/1.1 507 Insufficient Storage</D:status></D:response>`, c.Href)
	}
	for _, ch := range changes {
		if it, ok := c.items[ch.href]; ok && !ch.deleted {
			fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:getetag>%s</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, ch.href, xmlText(it.etag))
		} else {
			fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>`, ch.href)
		}
	}
	s.multistatus(w, b.String(), strconv.Itoa(newToken))
}

func (s *Server) sortedCols() []string {
	out := make([]string, 0, len(s.cols))
	for k := range s.cols {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]item) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
