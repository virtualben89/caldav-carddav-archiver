// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

var fastParams = Params{Memory: 64, Time: 1, Threads: 1}

func TestPasswordHashVerifyRehash(t *testing.T) {
	old := Current
	t.Cleanup(func() { Current = old })
	Current = fastParams

	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=64,t=1,p=1$") {
		t.Fatalf("unexpected PHC string %q", h)
	}
	if ok, rehash := VerifyPassword(h, "correct horse battery"); !ok || rehash {
		t.Fatalf("ok=%v rehash=%v", ok, rehash)
	}
	if ok, _ := VerifyPassword(h, "wrong horse battery"); ok {
		t.Fatal("wrong password accepted")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Fatal("salt not random")
	}
	// Parameters changed: still verifies, but asks for a rehash.
	Current = Params{Memory: 128, Time: 1, Threads: 1}
	if ok, rehash := VerifyPassword(h, "correct horse battery"); !ok || !rehash {
		t.Fatalf("after param change ok=%v rehash=%v", ok, rehash)
	}
	for _, bad := range []string{"", "$argon2i$v=19$m=64,t=1,p=1$AAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=99999999,t=1,p=1$AAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA", "plain"} {
		if ok, _ := VerifyPassword(bad, "x"); ok {
			t.Fatalf("malformed hash %q accepted", bad)
		}
	}
}

func TestDefaultParams(t *testing.T) {
	if DefaultParams != (Params{Memory: 64 * 1024, Time: 3, Threads: 4}) {
		t.Fatal("default Argon2id params changed")
	}
}

func TestValidatePassword(t *testing.T) {
	for pw, ok := range map[string]bool{
		"short":                    false,
		"exactly12chr":             true,
		"ääääääääääää":             true, // 12 runes
		strings.Repeat("a", 256):   true,
		strings.Repeat("a", 257):   false,
		"invalid\xffutf8xxxxxxxxx": false,
	} {
		if got := ValidatePassword(pw) == nil; got != ok {
			t.Errorf("%q: valid=%v want %v", pw, got, ok)
		}
	}
}

// RFC 6238 appendix B (SHA1, 8 digits, secret "12345678901234567890").
func TestHOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for ts, want := range map[int64]string{
		59: "94287082", 1111111109: "07081804", 1111111111: "14050471",
		1234567890: "89005924", 2000000000: "69279037", 20000000000: "65353130",
	} {
		if got := hotp(secret, uint64(ts/30), 8); got != want { //nolint:gosec // positive test vectors
			t.Errorf("T=%d: %s want %s", ts, got, want)
		}
	}
}

func TestVerifyTOTPSkewAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	cur := TOTPStep(now)
	for d, want := range map[int64]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		step, ok := VerifyTOTP(secret, TOTPCode(secret, cur+d), now, 0)
		if ok != want || (ok && step != cur+d) {
			t.Errorf("skew %d: ok=%v step=%d", d, ok, step)
		}
	}
	code := TOTPCode(secret, cur)
	if _, ok := VerifyTOTP(secret, code, now, cur); ok {
		t.Fatal("replayed step accepted")
	}
	if _, ok := VerifyTOTP(secret, TOTPCode(secret, cur-1), now, cur); ok {
		t.Fatal("older step accepted after newer one")
	}
	if _, ok := VerifyTOTP(secret, TOTPCode(secret, cur+1), now, cur); !ok {
		t.Fatal("next step rejected")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := VerifyTOTP(secret, bad, now, 0); ok {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestTOTPURI(t *testing.T) {
	u := TOTPURI("My Archive", "alice", []byte("12345678901234567890"))
	if !strings.HasPrefix(u, "otpauth://totp/My%20Archive:alice?") ||
		!strings.Contains(u, "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ") || !strings.Contains(u, "issuer=My+Archive") {
		t.Fatal(u)
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, err := NewRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`^[a-z2-9]{4}-[a-z2-9]{4}-[a-z2-9]{4}-[a-z2-9]{4}$`)
	seen := map[string]bool{}
	for _, c := range codes {
		if !re.MatchString(c) || seen[c] {
			t.Fatalf("bad or duplicate code %q", c)
		}
		seen[c] = true
	}
	if len(codes) != RecoveryCodeCount {
		t.Fatal(len(codes))
	}
	c := codes[0]
	if string(HashRecoveryCode(c)) != string(HashRecoveryCode(" "+strings.ToUpper(strings.ReplaceAll(c, "-", ""))+" ")) {
		t.Fatal("normalization differs")
	}
}

func TestThrottleBackoff(t *testing.T) {
	th := DefaultThrottle
	now := time.Unix(1000, 0)
	var fails []time.Time
	fail := func() { fails = append(fails, now) }
	for range 5 {
		fail()
	}
	if d := th.Blocked(fails, now); d != 0 {
		t.Fatalf("blocked after free failures: %v", d)
	}
	fail() // 6th: 1s
	if d := th.Blocked(fails, now); d != time.Second {
		t.Fatalf("6th failure: %v", d)
	}
	fail() // 7th: 2s
	fail() // 8th: 4s
	if d := th.Blocked(fails, now); d != 4*time.Second {
		t.Fatalf("8th failure: %v", d)
	}
	if d := th.Blocked(fails, now.Add(3*time.Second)); d != time.Second {
		t.Fatalf("block measured from the last failure: %v", d)
	}
	for range 30 {
		fail()
	}
	if d := th.Blocked(fails, now); d != 15*time.Minute {
		t.Fatalf("cap: %v", d)
	}
	if th.Blocked(nil, now) != 0 {
		t.Fatal("no failures must not block")
	}
	// Sliding window: after the window has passed, old failures no longer count.
	now = now.Add(31 * time.Minute)
	fail()
	if d := th.Blocked(fails, now); d != 0 {
		t.Fatalf("window not sliding: %v", d)
	}
}
