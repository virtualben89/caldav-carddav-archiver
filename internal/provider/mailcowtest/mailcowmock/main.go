// SPDX-License-Identifier: AGPL-3.0-only

// Command mailcowmock runs the fake Mailcow API standalone (test and
// screenshot helper only; not part of the archiver binary or image).
//
//	go run ./internal/provider/mailcowtest/mailcowmock -addr 127.0.0.1:18095 -key KEY -n 40
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/provider/mailcowtest"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18095", "listen address (keep it on loopback)")
	key := flag.String("key", "", "API key the mock accepts (required)")
	n := flag.Int("n", 40, "number of mailboxes")
	flag.Parse()
	if *key == "" {
		log.Fatal("-key is required")
	}
	mbs := mailcowtest.Generate(*n, "example.org", "example.net")
	mbs[0].Name, mbs[1].Name, mbs[2].Name = "Anna Becker", "Jürgen Weiß", "Zoë Martin"
	mbs[3].Attributes["shared"] = "1"
	mbs[3].Name = "Team Kalender"
	s := &mailcowtest.Server{Key: *key, Mailboxes: mbs}
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("fake Mailcow API on http://%s (%d mailboxes)", *addr, *n)
	log.Fatal(srv.ListenAndServe())
}
