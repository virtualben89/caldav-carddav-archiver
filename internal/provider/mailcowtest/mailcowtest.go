// SPDX-License-Identifier: AGPL-3.0-only

// Package mailcowtest is a fake mailcow-dockerized API for tests. Response
// shapes and error texts follow the mailcow OpenAPI spec and
// data/web/inc/sessions.inc.php / json_api.php (see docs/providers.md):
// 401 {"type":"error","msg":"authentication failed"} for a wrong key,
// 401 "api access denied for ip <ip>" for the IP allow list, 403 "API
// read/write access denied" for writes with a read-only key, {} for an empty
// mailbox list, and 200 with an error object for application errors.
package mailcowtest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Mailbox mirrors the fields of GET /api/v1/get/mailbox/all the archiver
// reads, plus a few more for realism.
type Mailbox struct {
	Username   string            `json:"username"`
	Name       string            `json:"name"`
	Domain     string            `json:"domain"`
	LocalPart  string            `json:"local_part"`
	Active     int               `json:"active"` // 1 active, 0 inactive, 2 login disabled
	ActiveInt  int               `json:"active_int"`
	Quota      int64             `json:"quota"`
	Messages   int               `json:"messages"`
	Attributes map[string]string `json:"attributes"`
	Created    string            `json:"created"`
}

// NewMailbox returns an active mailbox with typical attributes.
func NewMailbox(local, domain, name string) Mailbox {
	return Mailbox{Username: local + "@" + domain, Name: name, Domain: domain, LocalPart: local, Active: 1, ActiveInt: 1,
		Quota: 3072 << 20, Created: "2026-01-01 10:00:00",
		Attributes: map[string]string{"sogo_access": "1", "imap_access": "1", "dav_access": "1", "eas_access": "1",
			"pop3_access": "0", "smtp_access": "1", "sieve_access": "1", "shared": "0", "force_pw_update": "0"}}
}

// Generate returns n mailboxes spread over the given domains.
func Generate(n int, domains ...string) []Mailbox {
	out := make([]Mailbox, 0, n)
	for i := range n {
		d := domains[i%len(domains)]
		mb := NewMailbox(fmt.Sprintf("user%04d", i), d, fmt.Sprintf("User %04d", i))
		if i%50 == 7 {
			mb.Active, mb.ActiveInt = 0, 0
		}
		out = append(out, mb)
	}
	return out
}

// Server is the fake API. Fields may be changed between requests (guarded by mu).
type Server struct {
	*httptest.Server

	mu        sync.Mutex
	Key       string // read-write key
	ReadOnly  string // read-only key
	Mailboxes []Mailbox
	DenyIP    bool   // simulate API_ALLOW_FROM not containing the client
	Error200  string // answer GET with 200 {"type":"error","msg":Error200}
	Requests  int
}

// New starts a fake API with the given keys.
func New(key, readOnly string, mbs []Mailbox) *Server {
	s := &Server{Key: key, ReadOnly: readOnly, Mailboxes: mbs}
	s.Server = httptest.NewServer(s)
	return s
}

// Set changes the mock state under its lock.
func (s *Server) Set(f func(*Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errMsg(msg string) map[string]string { return map[string]string{"type": "error", "msg": msg} }

// ServeHTTP implements the API subset.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests++
	if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		// mailcow serves its HTML UI everywhere else
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>mailcow UI</body></html>"))
		return
	}
	key := r.Header.Get("X-API-Key")
	if key == "" || (key != s.Key && key != s.ReadOnly) {
		writeJSON(w, http.StatusUnauthorized, errMsg("authentication failed"))
		return
	}
	if s.DenyIP {
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, errMsg("api access denied for ip "+ip))
		return
	}
	if r.Method != http.MethodGet {
		if key == s.ReadOnly {
			writeJSON(w, http.StatusForbidden, errMsg("API read/write access denied"))
			return
		}
		writeJSON(w, http.StatusOK, []map[string]any{{"type": "success", "log": []string{}, "msg": []string{"noop"}}})
		return
	}
	if s.Error200 != "" {
		writeJSON(w, http.StatusOK, errMsg(s.Error200))
		return
	}
	switch {
	case r.URL.Path == "/api/v1/get/mailbox/all":
		if len(s.Mailboxes) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{})
			return
		}
		writeJSON(w, http.StatusOK, s.Mailboxes)
	case strings.HasPrefix(r.URL.Path, "/api/v1/get/mailbox/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/get/mailbox/")
		for _, mb := range s.Mailboxes {
			if mb.Username == id {
				writeJSON(w, http.StatusOK, mb)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		writeJSON(w, http.StatusNotFound, errMsg("route not found"))
	}
}
