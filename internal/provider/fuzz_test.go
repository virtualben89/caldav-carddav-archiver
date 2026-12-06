// SPDX-License-Identifier: AGPL-3.0-only

package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// FuzzParseMailcow: any status and body from the Mailcow API never panics,
// and every returned account has an address.
func FuzzParseMailcow(f *testing.F) {
	for _, s := range []string{`[{"username":"a@x.example","active":"1","domain":"x.example","name":"A","attributes":{"shared":"1"}}]`,
		`{"type":"error","msg":["api access denied"]}`, `{"type":"danger","msg":"x"}`, `{}`, `[]`, `null`, `<html>login</html>`,
		`{"username":"b@y","active":0}`, `[{"username":"","active_int":2}]`} {
		f.Add(200, []byte(s))
		f.Add(401, []byte(s))
	}
	f.Fuzz(func(t *testing.T, code int, body []byte) {
		accs, err := parseMailcow(code, body)
		if err != nil {
			return
		}
		for _, a := range accs {
			if !strings.Contains(a.Email, "@") {
				t.Fatalf("account without address: %+v", a)
			}
		}
	})
}

// jmapRT serves a fixed JMAP session and the fuzz body for every /jmap call.
type jmapRT struct{ body []byte }

const fuzzSession = `{"capabilities":{"urn:ietf:params:jmap:core":{"maxObjectsInGet":5}},"primaryAccounts":{"urn:stalwart:jmap":"m"}}`

func (j jmapRT) RoundTrip(req *http.Request) (*http.Response, error) {
	b := j.body
	if req.URL.Path == "/jmap/session" {
		b = []byte(fuzzSession)
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), Request: req}, nil
}

// FuzzStalwartAccounts drives the paging client with arbitrary JMAP answers:
// it must terminate (page cap) without panicking and only return accounts
// with an address.
func FuzzStalwartAccounts(f *testing.F) {
	for _, s := range []string{
		`{"methodResponses":[["x:Account/query",{"ids":["a"],"total":1},"q"],["x:Account/get",{"list":[{"id":"a","@type":"Individual",` +
			`"emailAddress":"a@x","description":"A","permissions":{"@type":"Merge","disabledPermissions":{"authenticate":true}}}]},"g"]]}`,
		`{"methodResponses":[["error",{"type":"forbidden","description":"no"},"q"]]}`,
		`{"methodResponses":[["x:Account/query",{"ids":["a","b","c","d","e"]},"q"]]}`,
		`{"methodResponses":[]}`, `[]`, `{"methodResponses":[["x:Account/get",{"list":null},"g"]]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		p, err := New(Config{Kind: KindStalwart, BaseURL: "https://mail.example", APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		p.(*stalwart).hc.Transport = jmapRT{body}
		accs, err := p.ListAccounts(context.Background())
		if err != nil {
			return
		}
		for _, a := range accs {
			if strings.TrimSpace(a.Email) == "" {
				t.Fatalf("account without address: %+v", a)
			}
		}
	})
}
