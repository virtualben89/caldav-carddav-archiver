// SPDX-License-Identifier: AGPL-3.0-only

package dav

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
)

// CheckBaseURL validates a server base URL: absolute http(s), no
// credentials, query or fragment. Plain http is allowed (callers warn).
func CheckBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http(s) URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return errors.New("must not contain credentials, query or fragment")
	}
	return nil
}

// CheckCAPEM verifies that b holds only parseable CERTIFICATE PEM blocks
// (at least one).
func CheckCAPEM(b []byte) error {
	rest, n := b, 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("unexpected PEM block %q", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return errors.New("no certificate found")
	}
	return nil
}
