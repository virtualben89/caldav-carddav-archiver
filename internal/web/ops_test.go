// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/jobs"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func TestCSVSafe(t *testing.T) {
	for in, want := range map[string]string{
		"=HYPERLINK(\"x\")": "'=HYPERLINK(\"x\")", "+1": "'+1", "-2+3": "'-2+3", "@SUM(A1)": "'@SUM(A1)",
		"\tx": "'\tx", "\rx": "'\rx", "user:1:admin": "user:1:admin", "": "", "a=b": "a=b",
	} {
		if got := csvSafe(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestMetricsTokenRequired(t *testing.T) {
	s := newTestServer(t, Options{MetricsToken: "0123456789abcdef"})
	h := s.MetricsHandler()
	for _, auth := range []string{"", "Bearer wrong", "0123456789abcdef", "Bearer 0123456789abcdef0"} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%q: %d", auth, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/metrics", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal(rec.Code)
	}
}

func TestFindRemoved(t *testing.T) {
	remote := []provider.RemoteAccount{{Email: "A@x", Active: true}, {Email: "off@x", Active: false}}
	got := jobs.FindRemoved(remote, []store.ServerAccount{{ID: 1, Email: "a@X"}, {ID: 2, Email: "off@x"}, {ID: 3, Email: "gone@x"}})
	if len(got) != 2 || got[0].ID != 2 || got[0].Reason != "inactive" || got[1].ID != 3 || got[1].Reason != "missing" {
		t.Fatalf("%+v", got)
	}
}
