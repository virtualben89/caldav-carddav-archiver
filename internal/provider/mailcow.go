// SPDX-License-Identifier: AGPL-3.0-only

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// mailcow talks to the mailcow-dockerized API (X-API-Key header; a
// read-only key is enough). Mailcow often answers HTTP 200 with
// {"type":"error","msg":...} or {} instead of an empty list.
type mailcow struct{ *client }

const mailcowMailboxes = "/api/v1/get/mailbox/all"

func (m *mailcow) Capabilities() Capabilities { return Caps(KindMailcow) }
func (m *mailcow) PrincipalURL(email string) string {
	return PrincipalURL(KindMailcow, email)
}
func (m *mailcow) ServiceLogin(email, svc string) (string, error) {
	return ServiceLogin(KindMailcow, email, svc)
}

func (m *mailcow) Test(ctx context.Context) (int, error) {
	accs, err := m.ListAccounts(ctx)
	return len(accs), err
}

// flex accepts a JSON string, number or bool (Mailcow mixes them).
type flex string

func (f *flex) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flex(s)
		return nil
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch x := v.(type) {
	case bool:
		*f = "0"
		if x {
			*f = "1"
		}
	case float64:
		*f = flex(strconv.FormatFloat(x, 'f', -1, 64))
	case nil:
		*f = ""
	}
	return nil
}

type mailcowMailbox struct {
	Username   string          `json:"username"`
	Name       string          `json:"name"`
	Domain     string          `json:"domain"`
	Active     flex            `json:"active"`
	ActiveInt  *flex           `json:"active_int"`
	Attributes map[string]flex `json:"attributes"`
}

type mailcowMsg struct {
	Type string `json:"type"`
	Msg  any    `json:"msg"` // string or list
}

func (m *mailcow) ListAccounts(ctx context.Context) ([]RemoteAccount, error) {
	code, body, err := m.do(ctx, http.MethodGet, mailcowMailboxes, http.Header{"X-API-Key": {m.cfg.APIKey}}, nil)
	if err != nil {
		return nil, err
	}
	return parseMailcow(code, body)
}

func parseMailcow(code int, body []byte) ([]RemoteAccount, error) {
	const where = "GET " + mailcowMailboxes
	body = bytes.TrimSpace(body)
	// Error objects come with 200 as well as 401/403.
	if len(body) > 0 && body[0] == '{' {
		var msg mailcowMsg
		if json.Unmarshal(body, &msg) == nil && (msg.Type == "error" || msg.Type == "danger") {
			return nil, mailcowError(code, msgText(msg.Msg))
		}
	}
	if code < 200 || code > 299 {
		return nil, statusError("GET", mailcowMailboxes, code)
	}
	var list []mailcowMailbox
	switch {
	case len(body) == 0:
		// Mailcow answers 200 with an empty body when no X-API-Key arrived
		// (e.g. stripped by a proxy); an empty list is "{}", never "".
		return nil, &Error{Kind: ErrUnauthorized, Msg: where + ": empty response (API key not received?)"}
	case bytes.Equal(body, []byte("{}")), bytes.Equal(body, []byte("[]")), bytes.Equal(body, []byte("null")):
		return []RemoteAccount{}, nil
	case body[0] == '[':
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, &Error{Kind: ErrUnexpected, Msg: where + ": response is not a mailbox list"}
		}
	case body[0] == '{': // a single mailbox object
		var one mailcowMailbox
		if err := json.Unmarshal(body, &one); err != nil || one.Username == "" {
			return nil, &Error{Kind: ErrUnexpected, Msg: where + ": response is not a mailbox list"}
		}
		list = []mailcowMailbox{one}
	default:
		// e.g. an HTML login page from a proxy in front of the API
		return nil, &Error{Kind: ErrUnexpected, Msg: where + ": response is not JSON (wrong API URL?)"}
	}
	out := make([]RemoteAccount, 0, len(list))
	seen := map[string]bool{}
	for _, mb := range list {
		email := strings.TrimSpace(mb.Username)
		if email == "" || !strings.Contains(email, "@") || seen[strings.ToLower(email)] {
			continue
		}
		seen[strings.ToLower(email)] = true
		active := mb.Active
		if mb.ActiveInt != nil {
			active = *mb.ActiveInt
		}
		kind := "user"
		if mb.Attributes["shared"] == "1" {
			kind = "shared"
		}
		d := strings.ToLower(mb.Domain)
		if d == "" {
			d = domainOf(email)
		}
		// active: 1 = active, 0 = inactive, 2 = login disabled (DAV login fails)
		out = append(out, RemoteAccount{ID: email, Email: email, Name: mb.Name, Domain: d, Active: active == "1", Kind: kind})
	}
	return out, nil
}

func msgText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, p := range x {
			if s, ok := p.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}

// mailcowError maps Mailcow's error texts ("authentication failed",
// "api access denied for ip ...", "API read/write access denied").
func mailcowError(code int, msg string) error {
	low := strings.ToLower(msg)
	k := ErrUnexpected
	switch {
	case strings.Contains(low, "denied"):
		k = ErrForbidden
	case strings.Contains(low, "authentication failed"), code == http.StatusUnauthorized:
		k = ErrUnauthorized
	case code == http.StatusForbidden:
		k = ErrForbidden
	case code == http.StatusNotFound || strings.Contains(low, "route not found"):
		k = ErrNotFound
	}
	if msg == "" {
		msg = "error without message"
	}
	return &Error{Kind: k, Msg: "Mailcow API: " + short(msg)}
}
