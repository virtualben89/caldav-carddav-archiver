// SPDX-License-Identifier: AGPL-3.0-only

// Package auth contains the credential primitives of the web UI: Argon2id
// password hashing, TOTP (RFC 6238), recovery codes and login throttling.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Password length limits (in characters).
const (
	MinPasswordLen = 12
	MaxPasswordLen = 256
)

// ErrPasswordLength is returned by ValidatePassword.
var ErrPasswordLength = fmt.Errorf("password must be %d to %d characters", MinPasswordLen, MaxPasswordLen)

// Params are Argon2id cost parameters.
type Params struct {
	Memory  uint32 // KiB
	Time    uint32
	Threads uint8
}

// DefaultParams are 64 MiB, 3 passes, 4 lanes.
var DefaultParams = Params{Memory: 64 * 1024, Time: 3, Threads: 4}

// Current are the parameters for new hashes. Tests may lower them; hashes
// with other parameters are flagged for rehash by VerifyPassword.
var Current = DefaultParams

const (
	saltLen = 16
	keyLen  = 32
)

// hashSem bounds concurrent hashes: each costs Memory KiB of RAM.
var hashSem = make(chan struct{}, 4)

func derive(pw string, salt []byte, p Params) []byte {
	hashSem <- struct{}{}
	defer func() { <-hashSem }()
	return argon2.IDKey([]byte(pw), salt, p.Time, p.Memory, p.Threads, keyLen)
}

// ValidatePassword checks the length policy.
func ValidatePassword(pw string) error {
	if n := utf8.RuneCountInString(pw); n < MinPasswordLen || n > MaxPasswordLen || !utf8.ValidString(pw) {
		return ErrPasswordLength
	}
	return nil
}

// HashPassword returns a PHC-encoded Argon2id hash with the Current params.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	p := Current
	key := derive(pw, salt, p)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

var errBadHash = errors.New("malformed password hash")

func parseHash(enc string) (Params, []byte, []byte, error) {
	var p Params
	parts := strings.Split(enc, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return p, nil, nil, errBadHash
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil {
		return p, nil, nil, errBadHash
	}
	// Bound the cost so a corrupted row cannot exhaust memory or CPU.
	if p.Memory < 8 || p.Memory > 1<<20 || p.Time < 1 || p.Time > 20 || p.Threads < 1 {
		return p, nil, nil, errBadHash
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	key, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(salt) < 8 || len(key) < 16 || len(key) > 64 {
		return p, nil, nil, errBadHash
	}
	return p, salt, key, nil
}

// VerifyPassword reports whether pw matches enc (constant-time compare) and
// whether enc should be replaced because its parameters are outdated.
func VerifyPassword(enc, pw string) (ok, rehash bool) {
	p, salt, key, err := parseHash(enc)
	if err != nil {
		DummyVerify(pw)
		return false, false
	}
	hashSem <- struct{}{}
	got := argon2.IDKey([]byte(pw), salt, p.Time, p.Memory, p.Threads, uint32(len(key))) //nolint:gosec // len(key) <= 64
	<-hashSem
	ok = subtle.ConstantTimeCompare(got, key) == 1
	return ok, ok && p != Current
}

var dummySalt = make([]byte, saltLen)

// DummyVerify spends the same time as a real verification. Used for unknown
// users so response timing does not reveal which usernames exist.
func DummyVerify(pw string) {
	_ = derive(pw, dummySalt, Current)
}
