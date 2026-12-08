// SPDX-License-Identifier: AGPL-3.0-only

package extract

import (
	"strings"
	"testing"
	"time"
)

// Regression: unfolding many continuation lines was quadratic.
func TestUnfoldLinear(t *testing.T) {
	big := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:x\r\n" + strings.Repeat(" y\r\n", 1<<20) + "END:VEVENT\r\nEND:VCALENDAR\r\n"
	start := time.Now()
	if f := Parse([]byte(big)); len(f.Summary) != 1+1<<20 {
		t.Fatalf("summary length %d", len(f.Summary))
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("not linear: %v", d)
	}
}
