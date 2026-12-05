// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 default; authenticator apps only support SHA1 reliably
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP parameters (RFC 6238 defaults understood by every authenticator app).
const (
	TOTPPeriod = 30
	TOTPDigits = 6
	totpSkew   = 1 // accepted steps before/after now
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret returns 20 random bytes (160 bits, RFC 4226 recommendation).
func NewTOTPSecret() ([]byte, error) {
	s := make([]byte, 20)
	_, err := rand.Read(s)
	return s, err
}

// EncodeSecret returns the base32 form shown to users for manual entry.
func EncodeSecret(secret []byte) string { return b32.EncodeToString(secret) }

// hotp is RFC 4226 with SHA1.
func hotp(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, v%mod)
}

// TOTPStep is the time step number for t.
func TOTPStep(t time.Time) int64 { return t.Unix() / TOTPPeriod }

// TOTPCode returns the code for a time step.
func TOTPCode(secret []byte, step int64) string {
	return hotp(secret, uint64(step), TOTPDigits) //nolint:gosec // steps are positive
}

// VerifyTOTP checks code against now ±1 step. Steps <= lastStep are rejected
// (replay of an already used code). It returns the matched step to persist.
func VerifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != TOTPDigits {
		return 0, false
	}
	cur := TOTPStep(now)
	var matched int64
	found := 0
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		s := cur + d
		// Compare all candidates (constant work), remember the match.
		if hmac.Equal([]byte(TOTPCode(secret, s)), []byte(code)) && s > lastStep {
			matched, found = s, 1
		}
	}
	return matched, found == 1
}

// TOTPURI builds the otpauth:// URI encoded in the enrollment QR code.
func TOTPURI(issuer, account string, secret []byte) string {
	v := url.Values{}
	v.Set("secret", EncodeSecret(secret))
	v.Set("issuer", issuer)
	v.Set("algorithm", "SHA1")
	v.Set("digits", fmt.Sprint(TOTPDigits))
	v.Set("period", fmt.Sprint(TOTPPeriod))
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	return "otpauth://totp/" + label + "?" + v.Encode()
}

// RecoveryCodeCount is the number of codes per user.
const RecoveryCodeCount = 10

var codeAlphabet = []byte("abcdefghjkmnpqrstuvwxyz23456789") // no 0/o/1/l/i

// NewRecoveryCodes returns RecoveryCodeCount codes like "abcd-efgh-jkmn-pqrs"
// (16 symbols of a 30-letter alphabet, ~78 bits each).
func NewRecoveryCodes() ([]string, error) {
	out := make([]string, 0, RecoveryCodeCount)
	buf := make([]byte, 16)
	for range RecoveryCodeCount {
		var sb strings.Builder
		for i := 0; i < len(buf); {
			if _, err := rand.Read(buf[i : i+1]); err != nil {
				return nil, err
			}
			if buf[i] >= 240 { // 240 = 8*30: reject to avoid modulo bias
				continue
			}
			if i > 0 && i%4 == 0 {
				sb.WriteByte('-')
			}
			sb.WriteByte(codeAlphabet[int(buf[i])%len(codeAlphabet)])
			i++
		}
		out = append(out, sb.String())
	}
	return out, nil
}

// NormalizeRecoveryCode lowercases and strips separators and spaces.
func NormalizeRecoveryCode(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '-' || r == ' ':
			return -1
		case r >= 'A' && r <= 'Z':
			return r + 32
		}
		return r
	}, s)
}

// HashRecoveryCode returns SHA-256 of the normalized code.
func HashRecoveryCode(code string) []byte {
	s := sha256.Sum256([]byte(NormalizeRecoveryCode(code)))
	return s[:]
}
