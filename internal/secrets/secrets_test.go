// SPDX-License-Identifier: AGPL-3.0-only

package secrets

import (
	"bytes"
	"errors"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestRoundTripAndRotation(t *testing.T) {
	old, err := New(key(1))
	if err != nil {
		t.Fatal(err)
	}
	aad := AccountAAD(7, "secret")
	ct, id, err := old.Encrypt([]byte("hunter2"), aad)
	if err != nil {
		t.Fatal(err)
	}
	if id != KeyID(key(1)) || bytes.Contains(ct, []byte("hunter2")) {
		t.Fatalf("bad ciphertext or id %q", id)
	}
	ct2, _, _ := old.Encrypt([]byte("hunter2"), aad)
	if bytes.Equal(ct, ct2) {
		t.Fatal("nonce reuse: identical ciphertexts")
	}

	// New key with the old one for decryption only.
	rotated, err := New(key(2), key(1))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := rotated.Decrypt(ct, id, aad)
	if err != nil || string(pt) != "hunter2" {
		t.Fatalf("decrypt with old key: %q %v", pt, err)
	}
	if rotated.CurrentKeyID() == id {
		t.Fatal("current key id must change")
	}
	newOnly, _ := New(key(2))
	if _, err := newOnly.Decrypt(ct, id, aad); err == nil {
		t.Fatal("expected unknown key id error")
	}
}

func TestTamperDetection(t *testing.T) {
	b, _ := New(key(3))
	aad := AccountAAD(1, "secret")
	ct, id, _ := b.Encrypt([]byte("s3cret"), aad)

	flipped := bytes.Clone(ct)
	flipped[len(flipped)-1] ^= 1
	cases := map[string]struct {
		ct  []byte
		aad []byte
	}{
		"flipped bit":  {flipped, aad},
		"other row":    {ct, AccountAAD(2, "secret")},
		"other column": {ct, AccountAAD(1, "restore_secret")},
		"truncated":    {ct[:10], aad},
		"empty":        {nil, aad},
	}
	for name, c := range cases {
		_, err := b.Decrypt(c.ct, id, c.aad)
		if !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: want ErrDecrypt, got %v", name, err)
		}
	}
	other, _ := New(key(4))
	if _, err := other.Decrypt(ct, other.CurrentKeyID(), aad); !errors.Is(err, ErrDecrypt) {
		t.Errorf("wrong key: want ErrDecrypt, got %v", err)
	}
}

func TestBadKeyLength(t *testing.T) {
	if _, err := New(make([]byte, 16)); err == nil {
		t.Fatal("expected error for short key")
	}
	if _, err := New(key(1), make([]byte, 31)); err == nil {
		t.Fatal("expected error for short old key")
	}
}
