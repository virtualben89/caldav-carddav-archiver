// SPDX-License-Identifier: AGPL-3.0-only

package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	nsDAV    = "DAV:"
	nsCalDAV = "urn:ietf:params:xml:ns:caldav"
	nsCardav = "urn:ietf:params:xml:ns:carddav"
	nsCS     = "http://calendarserver.org/ns/"
	nsApple  = "http://apple.com/ns/ical/"

	maxXMLDepth = 32
)

type multistatus struct {
	Responses []response `xml:"DAV: response"`
	SyncToken string     `xml:"DAV: sync-token"`
}

type response struct {
	Href      string     `xml:"DAV: href"`
	Status    string     `xml:"DAV: status"`
	Propstats []propstat `xml:"DAV: propstat"`
}

type propstat struct {
	Prop   prop   `xml:"DAV: prop"`
	Status string `xml:"DAV: status"`
}

type anyElem struct {
	XMLName xml.Name
}

type elems struct {
	Elems []anyElem `xml:",any"`
}

func (e *elems) has(space, local string) bool {
	if e == nil {
		return false
	}
	for _, x := range e.Elems {
		if x.XMLName.Space == space && x.XMLName.Local == local {
			return true
		}
	}
	return false
}

type hrefs struct {
	Hrefs []string `xml:"DAV: href"`
}

type prop struct {
	ResourceType         *elems `xml:"DAV: resourcetype"`
	DisplayName          string `xml:"DAV: displayname"`
	CalendarDescription  string `xml:"urn:ietf:params:xml:ns:caldav calendar-description"`
	AddressbookDescr     string `xml:"urn:ietf:params:xml:ns:carddav addressbook-description"`
	Color                string `xml:"http://apple.com/ns/ical/ calendar-color"`
	SupportedComponents  *comps `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set"`
	CTag                 string `xml:"http://calendarserver.org/ns/ getctag"`
	SyncToken            string `xml:"DAV: sync-token"`
	ETag                 string `xml:"DAV: getetag"`
	CalendarData         string `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
	AddressData          string `xml:"urn:ietf:params:xml:ns:carddav address-data"`
	CurrentUserPrincipal hrefs  `xml:"DAV: current-user-principal"`
	CalendarHomeSet      hrefs  `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
	AddressbookHomeSet   hrefs  `xml:"urn:ietf:params:xml:ns:carddav addressbook-home-set"`
	Privileges           *privs `xml:"DAV: current-user-privilege-set"`
}

type privs struct {
	Privileges []elems `xml:"DAV: privilege"`
}

type comps struct {
	Comps []struct {
		Name string `xml:"name,attr"`
	} `xml:"urn:ietf:params:xml:ns:caldav comp"`
}

// okProp merges the props of all 2xx propstats (servers report missing
// properties in a separate 404 propstat whose empty elements must be ignored).
func (r *response) okProp() (prop, bool) {
	var out prop
	found := false
	for _, ps := range r.Propstats {
		if statusCode(ps.Status)/100 != 2 {
			continue
		}
		found = true
		p := ps.Prop
		if p.ResourceType != nil {
			out.ResourceType = p.ResourceType
		}
		if p.SupportedComponents != nil {
			out.SupportedComponents = p.SupportedComponents
		}
		if p.Privileges != nil {
			out.Privileges = p.Privileges
		}
		for _, s := range []struct {
			dst *string
			src string
		}{
			{&out.DisplayName, p.DisplayName}, {&out.CalendarDescription, p.CalendarDescription},
			{&out.AddressbookDescr, p.AddressbookDescr}, {&out.Color, p.Color}, {&out.CTag, p.CTag},
			{&out.SyncToken, p.SyncToken}, {&out.ETag, p.ETag}, {&out.CalendarData, p.CalendarData},
			{&out.AddressData, p.AddressData},
		} {
			if s.src != "" {
				*s.dst = s.src
			}
		}
		out.CurrentUserPrincipal.Hrefs = append(out.CurrentUserPrincipal.Hrefs, p.CurrentUserPrincipal.Hrefs...)
		out.CalendarHomeSet.Hrefs = append(out.CalendarHomeSet.Hrefs, p.CalendarHomeSet.Hrefs...)
		out.AddressbookHomeSet.Hrefs = append(out.AddressbookHomeSet.Hrefs, p.AddressbookHomeSet.Hrefs...)
	}
	return out, found
}

// gone reports whether the response marks a deleted member: a 404 response
// status, or only non-2xx propstats of which at least one is 404.
func (r *response) gone() bool {
	if r.Status != "" {
		return statusCode(r.Status) == 404
	}
	if _, ok := r.okProp(); ok {
		return false
	}
	for _, ps := range r.Propstats {
		if statusCode(ps.Status) == 404 {
			return true
		}
	}
	return false
}

// statusCode parses "HTTP/1.1 404 Not Found"; 0 if malformed.
func statusCode(s string) int {
	f := strings.Fields(s)
	if len(f) < 2 || len(f[1]) != 3 {
		return 0
	}
	n := 0
	for _, c := range f[1] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

var errXMLTooDeep = errors.New("XML nesting too deep")

// parseMultistatus checks the nesting depth before unmarshaling, so a
// pathological document cannot exhaust the stack or memory.
func parseMultistatus(body []byte) (*multistatus, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	for {
		tok, err := d.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid XML: %w", err)
		}
		switch tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxXMLDepth {
				return nil, errXMLTooDeep
			}
		case xml.EndElement:
			depth--
		case xml.Directive:
			return nil, errors.New("XML directives (DTD) are not allowed")
		}
	}
	var ms multistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("invalid multistatus: %w", err)
	}
	return &ms, nil
}

// xmlEscape escapes s for use as element text in request bodies.
func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
