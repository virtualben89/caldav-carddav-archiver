// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"strings"
	"testing"
	"time"
)

func TestTimezone(t *testing.T) {
	c, err := Load(env(nil))
	if err != nil || c.Location != time.UTC {
		t.Fatalf("default: %v %v", c.Location, err)
	}
	c, err = Load(env(map[string]string{"ARCHIVER_TIMEZONE": "Europe/Berlin"}))
	if err != nil || c.Location.String() != "Europe/Berlin" {
		t.Fatalf("Berlin: %v %v", c.Location, err)
	}
	for _, bad := range []string{"Mars/Olympus", "Local", "../etc/passwd"} {
		if _, err := Load(env(map[string]string{"ARCHIVER_TIMEZONE": bad})); err == nil || !strings.Contains(err.Error(), "ARCHIVER_TIMEZONE") {
			t.Errorf("%q: want error, got %v", bad, err)
		}
	}
}
