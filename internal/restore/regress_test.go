// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"strings"
	"testing"
	"time"
)

// Regression: a line of invalid UTF-8 (no rune start within 75 bytes) made
// fold loop forever; many continuation lines were quadratic.
func TestFoldInvalidUTF8AndLongInput(t *testing.T) {
	raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\r\nATTENDEE:" + strings.Repeat("\x80", 200) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if out := StripScheduling(raw); !strings.Contains(out, "SCHEDULE-AGENT=CLIENT") {
		t.Fatal(out)
	}
	big := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\r\nDESCRIPTION:x\r\n" + strings.Repeat(" y\r\n", 1<<20) + "END:VEVENT\r\nEND:VCALENDAR\r\n"
	start := time.Now()
	out, ok := RewriteUID(big, "a", "b")
	if !ok || len(out) != len(big) {
		t.Fatal("rewrite failed")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("not linear: %v", d)
	}
}
