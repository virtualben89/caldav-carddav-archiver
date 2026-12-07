// SPDX-License-Identifier: AGPL-3.0-only

// Command davmock runs the fake DAV server standalone with one calendar of
// events and tasks, in the mode of servers that accept one component type
// per calendar (test and screenshot helper only; not part of the archiver
// binary or image). It prints its URL and serves until interrupted.
//
//	go run ./internal/dav/davtest/davmock -user dora -pass secret
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
)

func main() {
	user := flag.String("user", "dora", "login")
	pass := flag.String("pass", "", "password (required)")
	flag.Parse()
	if *pass == "" {
		log.Fatal("-pass is required")
	}
	s := davtest.New(*user, *pass)
	defer s.Close()
	s.OneComponent = true
	s.AddCollection(&davtest.Collection{Href: "/dav/cal/main/", Kind: "calendar", Name: "Büro", Comps: []string{"VEVENT", "VTODO"}})
	for i, sum := range []string{"Teamrunde", "Kundentermin", "Quartalsplanung"} {
		s.Put("/dav/cal/main/", fmt.Sprintf("e%d.ics", i), fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//davmock//EN\r\n"+
			"BEGIN:VEVENT\r\nUID:e%d@davmock\r\nDTSTAMP:20261201T090000Z\r\nDTSTART:2026121%dT090000Z\r\nDTEND:2026121%dT100000Z\r\n"+
			"SUMMARY:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i+1, i+1, sum))
	}
	for i, sum := range []string{"Angebot schreiben", "Reisekosten abrechnen"} {
		s.Put("/dav/cal/main/", fmt.Sprintf("t%d.ics", i), fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//davmock//EN\r\n"+
			"BEGIN:VTODO\r\nUID:t%d@davmock\r\nDTSTAMP:20261201T090000Z\r\nDUE:2026122%dT170000Z\r\nSUMMARY:%s\r\nEND:VTODO\r\nEND:VCALENDAR\r\n",
			i, i+1, sum))
	}
	fmt.Println(s.URL)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
}
