// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"strings"
	"testing"
)

var contentSeeds = []string{
	"BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:abc\r\nORGANIZER;CN=\"A;B:C\";SCHEDULE-AGENT=SERVER:mailto:a@x\r\n" +
		"ATTENDEE;SCHEDULE-STATUS=1.2:mailto:b@x\r\nBEGIN:VALARM\r\nATTENDEE:mailto:c@x\r\nUID:abc\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:abc\r\nRECURRENCE-ID:20261201T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
	"BEGIN:VCARD\nVERSION:4.0\nUID:urn:uuid:1\nFN:x\nEND:VCARD\n",
	"BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + strings.Repeat("ü", 60) + "\r\nATTENDEE;CN=" + strings.Repeat("x", 200) + ":mailto:y@x\r\n END:VEVENT\r\n",
	"uid:abc\r\n\tfolded\r\n",
}

// FuzzRewriteUID: arbitrary content and UIDs never panic or hang; a
// successful rewrite contains the new UID.
func FuzzRewriteUID(f *testing.F) {
	for _, s := range contentSeeds {
		f.Add(s, "abc", "new-uid")
	}
	f.Fuzz(func(t *testing.T, raw, oldUID, newUID string) {
		if strings.ContainsAny(newUID, "\r\n") {
			return // UIDs we assign are UUIDs
		}
		out, ok := RewriteUID(raw, oldUID, newUID)
		if ok && !strings.Contains(strings.Join(unfoldAll(out), "\n"), newUID) {
			t.Fatalf("rewritten output lacks %q", newUID)
		}
		if !ok && out != raw {
			t.Fatal("unchanged input was modified")
		}
	})
}

// FuzzStripScheduling: never panics or hangs, and is idempotent.
func FuzzStripScheduling(f *testing.F) {
	for _, s := range contentSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		once := StripScheduling(raw)
		if twice := StripScheduling(once); twice != once {
			t.Fatalf("not idempotent:\n%q\n%q", once, twice)
		}
		_ = HasScheduling(raw)
	})
}

func unfoldAll(s string) []string {
	var out []string
	for _, l := range splitLines(s) {
		out = append(out, l.text)
	}
	return out
}
