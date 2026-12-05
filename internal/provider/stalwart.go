// SPDX-License-Identifier: AGPL-3.0-only

package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// stalwart talks to Stalwart's JMAP management API (capability
// "urn:stalwart:jmap", objects x:Account / x:Domain; Stalwart >= 0.14 /
// v1.x). Authentication: an API key as bearer token, or "user:password"
// as basic auth. Listing needs the permissions sysAccountQuery and
// sysAccountGet (plus authenticate).
type stalwart struct {
	*client
}

const stalwartCap = "urn:stalwart:jmap"

func (s *stalwart) Capabilities() Capabilities { return Caps(KindStalwart) }
func (s *stalwart) PrincipalURL(email string) string {
	return PrincipalURL(KindStalwart, email)
}
func (s *stalwart) ServiceLogin(email, svc string) (string, error) {
	return ServiceLogin(KindStalwart, email, svc)
}

func (s *stalwart) Test(ctx context.Context) (int, error) {
	accs, err := s.ListAccounts(ctx)
	return len(accs), err
}

func (s *stalwart) auth() http.Header {
	if strings.Contains(s.cfg.APIKey, ":") { // "user:password" (API keys never contain ':')
		return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(s.cfg.APIKey))}}
	}
	return http.Header{"Authorization": {"Bearer " + s.cfg.APIKey}}
}

type jmapSession struct {
	Capabilities map[string]json.RawMessage `json:"capabilities"`
	Primary      map[string]string          `json:"primaryAccounts"`
}

// session returns the management account id and the server's get limit.
// The session's apiUrl is ignored on purpose: requests always go to the
// configured origin.
func (s *stalwart) session(ctx context.Context) (string, int, error) {
	code, body, err := s.do(ctx, http.MethodGet, "/jmap/session", s.auth(), nil)
	if err != nil {
		return "", 0, err
	}
	if code != http.StatusOK {
		return "", 0, statusError("GET", "/jmap/session", code)
	}
	var sess jmapSession
	if err := json.Unmarshal(body, &sess); err != nil {
		return "", 0, &Error{Kind: ErrUnexpected, Msg: "GET /jmap/session: response is not a JMAP session (wrong API URL?)"}
	}
	acct := sess.Primary[stalwartCap]
	if acct == "" {
		return "", 0, &Error{Kind: ErrNotSupported, Msg: "server does not offer the Stalwart management API (" + stalwartCap + "); Stalwart v1.x is required"}
	}
	limit := 500
	var core struct {
		MaxObjectsInGet int `json:"maxObjectsInGet"`
	}
	if json.Unmarshal(sess.Capabilities["urn:ietf:params:jmap:core"], &core) == nil && core.MaxObjectsInGet > 0 && core.MaxObjectsInGet < limit {
		limit = core.MaxObjectsInGet
	}
	return acct, limit, nil
}

type stalwartAccount struct {
	ID          string  `json:"id"`
	Type        string  `json:"@type"`
	Name        string  `json:"name"`
	Email       string  `json:"emailAddress"`
	Description *string `json:"description"`
	Permissions struct {
		Type     string          `json:"@type"`
		Enabled  map[string]bool `json:"enabledPermissions"`
		Disabled map[string]bool `json:"disabledPermissions"`
	} `json:"permissions"`
}

// active: Stalwart has no enabled flag; an account that may not
// "authenticate" cannot log in.
func (a stalwartAccount) active() bool {
	switch a.Permissions.Type {
	case "Replace":
		return a.Permissions.Enabled["authenticate"]
	case "Merge":
		return !a.Permissions.Disabled["authenticate"]
	}
	return true
}

type jmapResponse struct {
	MethodResponses [][3]json.RawMessage `json:"methodResponses"`
}

// maxPages bounds a listing (also against a server that never ends paging).
const maxPages = 1000

func (s *stalwart) ListAccounts(ctx context.Context) ([]RemoteAccount, error) {
	acct, limit, err := s.session(ctx)
	if err != nil {
		return nil, err
	}
	if s.cfg.PageSize > 0 && s.cfg.PageSize < limit {
		limit = s.cfg.PageSize
	}
	out := []RemoteAccount{}
	seen := map[string]bool{}
	for page, pos := 0, 0; page < maxPages; page++ {
		ids, list, total, err := s.page(ctx, acct, pos, limit)
		if err != nil {
			return nil, err
		}
		for _, a := range list {
			email := strings.TrimSpace(a.Email)
			if email == "" || seen[a.ID] {
				continue // accounts without an address have no DAV home we could name
			}
			seen[a.ID] = true
			kind := "user"
			if a.Type == "Group" {
				kind = "group"
			}
			name := ""
			if a.Description != nil {
				name = *a.Description
			}
			out = append(out, RemoteAccount{ID: a.ID, Email: email, Name: name, Domain: domainOf(email), Active: a.active(), Kind: kind})
		}
		pos += ids
		if ids < limit || (total >= 0 && pos >= total) {
			return out, nil
		}
	}
	return nil, &Error{Kind: ErrUnexpected, Msg: "x:Account/query: too many pages"}
}

// page runs x:Account/query + x:Account/get (back-reference) in one request.
func (s *stalwart) page(ctx context.Context, acct string, pos, limit int) (int, []stalwartAccount, int, error) {
	req := map[string]any{
		"using": []string{"urn:ietf:params:jmap:core", stalwartCap},
		"methodCalls": []any{
			[]any{"x:Account/query", map[string]any{"accountId": acct, "position": pos, "limit": limit, "calculateTotal": true}, "q"},
			[]any{"x:Account/get", map[string]any{"accountId": acct,
				"#ids":       map[string]string{"resultOf": "q", "name": "x:Account/query", "path": "/ids"},
				"properties": []string{"name", "emailAddress", "@type", "description", "permissions"}}, "g"},
		},
	}
	body, _ := json.Marshal(req)
	hdr := s.auth()
	hdr.Set("Content-Type", "application/json")
	code, data, err := s.do(ctx, http.MethodPost, "/jmap", hdr, body)
	if err != nil {
		return 0, nil, 0, err
	}
	if code != http.StatusOK {
		return 0, nil, 0, statusError("POST", "/jmap", code)
	}
	var resp jmapResponse
	if err := json.Unmarshal(data, &resp); err != nil || len(resp.MethodResponses) == 0 {
		return 0, nil, 0, &Error{Kind: ErrUnexpected, Msg: "POST /jmap: response is not a JMAP response"}
	}
	var (
		ids   = -1
		total = -1
		list  []stalwartAccount
	)
	for _, mr := range resp.MethodResponses {
		var name string
		_ = json.Unmarshal(mr[0], &name)
		switch name {
		case "error":
			var e struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			}
			_ = json.Unmarshal(mr[1], &e)
			k := ErrUnexpected
			switch e.Type {
			case "forbidden", "accountNotFound", "accountNotSupportedByMethod":
				k = ErrForbidden
			case "unknownMethod":
				k = ErrNotSupported
			}
			return 0, nil, 0, &Error{Kind: k, Msg: fmt.Sprintf("x:Account: %s %s", e.Type, short(e.Description))}
		case "x:Account/query":
			var q struct {
				IDs   []string `json:"ids"`
				Total *int     `json:"total"`
			}
			if err := json.Unmarshal(mr[1], &q); err != nil {
				return 0, nil, 0, &Error{Kind: ErrUnexpected, Msg: "x:Account/query: unexpected response"}
			}
			ids = len(q.IDs)
			if q.Total != nil {
				total = *q.Total
			}
		case "x:Account/get":
			var g struct {
				List []stalwartAccount `json:"list"`
			}
			if err := json.Unmarshal(mr[1], &g); err != nil {
				return 0, nil, 0, &Error{Kind: ErrUnexpected, Msg: "x:Account/get: unexpected response"}
			}
			list = g.List
		}
	}
	if ids < 0 {
		return 0, nil, 0, &Error{Kind: ErrUnexpected, Msg: "x:Account/query: missing in response"}
	}
	return ids, list, total, nil
}
