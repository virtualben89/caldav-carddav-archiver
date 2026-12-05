// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"
)

func TestReadPasswordLines(t *testing.T) {
	m, err := readPasswordLines(strings.NewReader("A@x.de\tp\tw\r\n\nb@x.de\tsecond\n"))
	if err != nil || m["a@x.de"] != "p\tw" || m["b@x.de"] != "second" || len(m) != 2 {
		t.Fatalf("%v %v", m, err)
	}
	for _, in := range []string{"", "no-tab-secret\n", "a@x\t\n"} {
		_, err := readPasswordLines(strings.NewReader(in))
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", in, err)
		}
	}
}
