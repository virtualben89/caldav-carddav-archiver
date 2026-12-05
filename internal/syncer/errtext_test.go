// SPDX-License-Identifier: AGPL-3.0-only

package syncer

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
)

func fakeT(key string, args ...any) string { return fmt.Sprint(key, args) }

func TestLocalizeGuard(t *testing.T) {
	err := GuardDeletions(true, 6, 21, 15, 50, 10)
	if got := Localize(err.Error(), fakeT); got != "err.guard_items[15 21 50 10]" {
		t.Fatalf("items: %q", got)
	}
	err = GuardDeletions(true, 0, 7, 7, 50, 10)
	if got := Localize(err.Error(), fakeT); got != "err.guard_empty[7]" {
		t.Fatalf("empty: %q", got)
	}
	joined := "collection /a: boom; " + fmt.Sprintf(fmtGuardCols, 2, "calendar")
	if got := Localize(joined, fakeT); got != "collection /a: boom; err.guard_collections[2 calendar]" {
		t.Fatalf("collections: %q", got)
	}
}

func TestLocalizeCategory(t *testing.T) {
	err := &dav.StatusError{Method: "PROPFIND", Path: "/x", Code: 401}
	got := Localize("collection /c: "+tagged(err), fakeT)
	if !strings.Contains(got, "err.cat.auth[]: ") || strings.Contains(got, "[auth]") {
		t.Fatalf("got %q", got)
	}
	if tagged(errors.New("plain")) != "plain" {
		t.Fatal("other errors stay untagged")
	}
}
