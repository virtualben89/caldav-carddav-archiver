// SPDX-License-Identifier: AGPL-3.0-only

package notify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// fakeSMTP is a minimal SMTP server (EHLO, STARTTLS, AUTH PLAIN, MAIL,
// RCPT, DATA, QUIT) recording what it received.
type fakeSMTP struct {
	ln       net.Listener
	cert     tls.Certificate
	starttls bool // advertise STARTTLS
	implicit bool // TLS from the first byte

	mu     sync.Mutex
	auth   string // decoded AUTH PLAIN
	tls    bool   // auth/data happened over TLS
	from   string
	rcpts  []string
	data   string
	authOK bool
}

func testCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "smtp.test"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func newFakeSMTP(t *testing.T, starttls, implicit bool) (*fakeSMTP, string) {
	t.Helper()
	cert, caPEM := testCert(t)
	f := &fakeSMTP{cert: cert, starttls: starttls, implicit: implicit}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.ln = ln
	if implicit {
		f.ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	}
	t.Cleanup(func() { _ = f.ln.Close() })
	go func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f, caPEM
}

type smtpState struct {
	auth        string
	tls, authOK bool
}

func (f *fakeSMTP) state() smtpState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return smtpState{f.auth, f.tls, f.authOK}
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	secure := f.implicit
	r, w := bufio.NewReader(c), bufio.NewWriter(c)
	say := func(s string) { _, _ = w.WriteString(s + "\r\n"); _ = w.Flush() }
	say("220 smtp.test ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		up := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(up, "EHLO"):
			ext := []string{"250-smtp.test", "250-AUTH PLAIN"}
			if f.starttls && !secure {
				ext = append(ext, "250-STARTTLS")
			}
			for _, e := range ext {
				say(e)
			}
			say("250 8BITMIME")
		case up == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{f.cert}, MinVersion: tls.VersionTLS12})
			if tc.HandshakeContext(context.Background()) != nil {
				return
			}
			c, secure = tc, true
			r, w = bufio.NewReader(c), bufio.NewWriter(c)
		case strings.HasPrefix(up, "AUTH PLAIN"):
			b, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(cmd[len("AUTH PLAIN"):]))
			f.mu.Lock()
			f.auth, f.tls = string(b), secure
			f.authOK = string(b) == "\x00user\x00smtp-pw"
			ok := f.authOK
			f.mu.Unlock()
			if ok {
				say("235 ok")
			} else {
				say("535 5.7.8 authentication failed")
			}
		case strings.HasPrefix(up, "MAIL FROM:"):
			f.mu.Lock()
			f.from = cmd[10:]
			f.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(up, "RCPT TO:"):
			f.mu.Lock()
			f.rcpts = append(f.rcpts, cmd[8:])
			f.mu.Unlock()
			say("250 ok")
		case up == "DATA":
			say("354 send")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data, f.tls = b.String(), f.tls || secure
			f.mu.Unlock()
			say("250 queued")
		case up == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func smtpChannel(f *fakeSMTP, mode, caPEM string) store.Channel {
	return store.Channel{Kind: "smtp", Config: store.ChannelConfig{Host: "127.0.0.1", Port: f.port(), TLS: mode, Username: "user",
		From: "Archiver <archiver@example.org>", To: []string{"ops@example.org", "Second <b@example.org>"}, CAPEM: caPEM}}
}

func TestSMTPStartTLS(t *testing.T) {
	f, ca := newFakeSMTP(t, true, false)
	m := testMessage()
	m.Title = "[Archive] Sync failed: ä\r\nBcc: injected@evil.example"
	m.Body = "Zeile 1\nUmlaute äöü and a long line " + strings.Repeat("x", 120)
	if err := sendSMTP(context.Background(), smtpChannel(f, "starttls", ca), store.ChannelSecrets{Password: "smtp-pw"}, m); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authOK || !f.tls || !strings.HasPrefix(f.from, "<archiver@example.org>") || len(f.rcpts) != 2 || f.rcpts[1] != "<b@example.org>" {
		t.Fatalf("auth %v tls %v from %q rcpts %v", f.authOK, f.tls, f.from, f.rcpts)
	}
	msg, err := mail.ReadMessage(strings.NewReader(f.data))
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if msg.Header.Get("Bcc") != "" || strings.Contains(f.data, "\r\nBcc:") || !strings.Contains(subj, "Sync failed: ä Bcc: injected") ||
		msg.Header.Get("Content-Transfer-Encoding") != "quoted-printable" || msg.Header.Get("Auto-Submitted") != "auto-generated" {
		t.Fatalf("headers: %v / %q", msg.Header, subj)
	}
	// Unknown CA: refused.
	if err := sendSMTP(context.Background(), smtpChannel(f, "starttls", ""), store.ChannelSecrets{Password: "smtp-pw"}, m); err == nil {
		t.Fatal("untrusted certificate accepted")
	}
}

func TestSMTPImplicitTLSAndPlain(t *testing.T) {
	f, ca := newFakeSMTP(t, false, true)
	if err := sendSMTP(context.Background(), smtpChannel(f, "tls", ca), store.ChannelSecrets{Password: "smtp-pw"}, testMessage()); err != nil {
		t.Fatal(err)
	}
	if st := f.state(); !st.tls || !st.authOK {
		t.Fatal("implicit TLS not used")
	}
	// A server without STARTTLS in starttls mode: no downgrade, no password sent.
	g, _ := newFakeSMTP(t, false, false)
	err := sendSMTP(context.Background(), smtpChannel(g, "starttls", ""), store.ChannelSecrets{Password: "smtp-pw"}, testMessage())
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") || g.state().auth != "" {
		t.Fatalf("downgrade: %v", err)
	}
	// Mode "none" is an explicit choice: plain AUTH allowed; wrong password reported without the password.
	if err := sendSMTP(context.Background(), smtpChannel(g, "none", ""), store.ChannelSecrets{Password: "smtp-pw"}, testMessage()); err != nil || g.state().tls {
		t.Fatalf("plain: %v", err)
	}
	err = sendSMTP(context.Background(), smtpChannel(g, "none", ""), store.ChannelSecrets{Password: "wrong-secret"}, testMessage())
	if err == nil || strings.Contains(err.Error(), "wrong-secret") || !strings.Contains(err.Error(), "535") {
		t.Fatalf("auth failure: %v", err)
	}
	// Plain auth refuses an unencrypted connection unless allowed.
	if _, _, err := (plainAuth{"u", "p", false}).Start(&smtp.ServerInfo{Name: "mail.example"}); err == nil {
		t.Fatal("plain auth over cleartext")
	}
	for _, bad := range []store.ChannelConfig{
		{Host: "", Port: 25, TLS: "none", From: "a@x", To: []string{"b@x"}},
		{Host: "h", Port: 0, TLS: "none", From: "a@x", To: []string{"b@x"}},
		{Host: "h", Port: 25, TLS: "ssl", From: "a@x", To: []string{"b@x"}},
		{Host: "h", Port: 25, TLS: "tls", From: "not an address", To: []string{"b@x"}},
		{Host: "h", Port: 25, TLS: "tls", From: "a@x", To: []string{"b@x\r\nBcc: c@x"}},
		{Host: "h", Port: 25, TLS: "tls", From: "a@x"},
	} {
		if CheckSMTP(bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
