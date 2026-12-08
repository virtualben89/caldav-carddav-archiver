// SPDX-License-Identifier: AGPL-3.0-only

package dav

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func addFixtures(f *testing.F) {
	files, _ := filepath.Glob("testdata/*.xml")
	for _, p := range files {
		b, err := os.ReadFile(p) //nolint:gosec // test fixtures
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/c/a.ics</d:href>` +
		`<d:status>HTTP/1.1 404 Not Found</d:status></d:response><d:sync-token>t2</d:sync-token></d:multistatus>`))
	f.Add([]byte(`<!DOCTYPE x [<!ENTITY a "b">]><multistatus xmlns="DAV:"/>`))
	f.Add([]byte(strings.Repeat("<a>", 40)))
}

// FuzzParseMultistatus: arbitrary XML must never panic the parser, and the
// depth limit holds.
func FuzzParseMultistatus(f *testing.F) {
	addFixtures(f)
	f.Fuzz(func(_ *testing.T, body []byte) {
		ms, err := parseMultistatus(body)
		if err != nil {
			return
		}
		for _, r := range ms.Responses {
			_, _ = r.okProp()
			_ = r.gone()
			_ = statusCode(r.Status)
		}
	})
}

// staticRT answers every request with a 207 and the given body.
type staticRT []byte

func (b staticRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusMultiStatus, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)),
		Request: req}, nil
}

// FuzzSyncCollection runs the full sync-collection client logic against
// an arbitrary server answer: no panic, and every href in the result is a
// canonical path on the configured origin (never another host).
func FuzzSyncCollection(f *testing.F) {
	addFixtures(f)
	f.Add([]byte(`<multistatus xmlns="DAV:"><response><href>http://other.example/x.ics</href><propstat><prop><getetag>"1"</getetag></prop>` +
		`<status>HTTP/1.1 200 OK</status></propstat></response><sync-token>x</sync-token></multistatus>`))
	f.Add([]byte(`<multistatus xmlns="DAV:"><response><href>/cal/</href><status>HTTP/1.1 507 Insufficient Storage</status></response>` +
		`<response><href>/cal/%2e%2e/b.ics</href><propstat><prop><getetag>"1"</getetag></prop><status>HTTP/1.1 200 OK</status></propstat>` +
		`</response><sync-token>y</sync-token></multistatus>`))
	f.Fuzz(func(t *testing.T, body []byte) {
		c, err := New(Options{BaseURL: "https://dav.example/", Username: "u", Password: "p",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		c.hc.Transport = staticRT(body)
		res, err := c.SyncCollection(context.Background(), "/cal/", "tok")
		if err != nil {
			return
		}
		for _, h := range append(append([]string{}, res.Deleted...), func() (o []string) {
			for _, r := range res.Changed {
				o = append(o, r.Href)
			}
			return o
		}()...) {
			if !strings.HasPrefix(h, "/") || strings.HasPrefix(h, "//") {
				t.Fatalf("href %q not a local path", h)
			}
			if again, err := c.Canonical(h); err != nil || again != h {
				t.Fatalf("href %q not canonical (%q, %v)", h, again, err)
			}
		}
	})
}
