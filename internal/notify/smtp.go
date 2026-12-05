// SPDX-License-Identifier: AGPL-3.0-only

package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// plainAuth is SMTP AUTH PLAIN that refuses unencrypted connections unless
// the channel explicitly uses TLS mode "none" (net/smtp.PlainAuth would also
// refuse, but cannot be overridden for that explicit choice).
type plainAuth struct {
	user, pass    string
	allowInsecure bool
}

func (a plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !a.allowInsecure {
		return "", nil, errors.New("refusing to send the password over an unencrypted connection")
	}
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

// CheckSMTP validates the SMTP settings of a channel.
func CheckSMTP(c store.ChannelConfig) error {
	switch {
	case c.Host == "" || strings.ContainsAny(c.Host, " /:\r\n") && net.ParseIP(c.Host) == nil:
		return errors.New("invalid host")
	case c.Port < 1 || c.Port > 65535:
		return errors.New("invalid port")
	case c.TLS != "starttls" && c.TLS != "tls" && c.TLS != "none":
		return errors.New("invalid TLS mode")
	case len(c.To) == 0 || len(c.To) > 20:
		return errors.New("1 to 20 recipients")
	}
	if _, err := mail.ParseAddress(c.From); err != nil {
		return errors.New("invalid sender address")
	}
	for _, to := range c.To {
		if _, err := mail.ParseAddress(to); err != nil {
			return errors.New("invalid recipient address")
		}
	}
	if c.CAPEM != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(c.CAPEM)) {
		return errors.New("no certificate in the CA PEM")
	}
	return nil
}

// buildMail renders an RFC 5322 text/plain message (quoted-printable body,
// RFC 2047 encoded subject, so header injection is impossible).
func buildMail(from string, to []string, m Message) []byte {
	var b bytes.Buffer
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	host := "archiver.invalid"
	if a, err := mail.ParseAddress(from); err == nil {
		if _, h, ok := strings.Cut(a.Address, "@"); ok {
			host = h
		}
	}
	hdr := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	hdr("From", from)
	hdr("To", strings.Join(to, ", "))
	hdr("Subject", mime.QEncoding.Encode("utf-8", oneLine(m.Title)))
	hdr("Date", m.Time.Format(time.RFC1123Z))
	hdr("Message-ID", "<"+hex.EncodeToString(id)+"@"+host+">")
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=utf-8")
	hdr("Content-Transfer-Encoding", "quoted-printable")
	hdr("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = qp.Write([]byte(strings.ReplaceAll(m.Body, "\n", "\r\n")))
	_ = qp.Close()
	return b.Bytes()
}

func sendSMTP(ctx context.Context, ch store.Channel, sec store.ChannelSecrets, m Message) error {
	c := ch.Config
	if err := CheckSMTP(c); err != nil {
		return err
	}
	tlsCfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pool.AppendCertsFromPEM([]byte(c.CAPEM))
		tlsCfg.RootCAs = pool
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	d := &net.Dialer{Timeout: httpTimeout}
	var conn net.Conn
	var err error
	if c.TLS == "tls" {
		conn, err = (&tls.Dialer{NetDialer: d, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp %s: %w", addr, err)
	}
	deadline := time.Now().Add(time.Minute)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp %s: %w", addr, err)
	}
	defer func() { _ = cl.Close() }()
	step := func(what string, err error) error {
		if err != nil {
			return fmt.Errorf("smtp %s %s: %w", addr, what, err)
		}
		return nil
	}
	if c.TLS == "starttls" {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return fmt.Errorf("smtp %s: server does not offer STARTTLS", addr)
		}
		if err := step("starttls", cl.StartTLS(tlsCfg)); err != nil {
			return err
		}
	}
	if c.Username != "" {
		if err := step("auth", cl.Auth(plainAuth{c.Username, sec.Password, c.TLS == "none"})); err != nil {
			return err
		}
	}
	from, _ := mail.ParseAddress(c.From)
	if err := step("mail", cl.Mail(from.Address)); err != nil {
		return err
	}
	for _, to := range c.To {
		a, _ := mail.ParseAddress(to)
		if err := step("rcpt", cl.Rcpt(a.Address)); err != nil {
			return err
		}
	}
	w, err := cl.Data()
	if err := step("data", err); err != nil {
		return err
	}
	if _, err := w.Write(buildMail(c.From, c.To, m)); err != nil {
		return step("data", err)
	}
	if err := step("data", w.Close()); err != nil {
		return err
	}
	return step("quit", cl.Quit())
}
