// SPDX-License-Identifier: AGPL-3.0-only

// Package secrets encrypts stored credentials with AES-256-GCM.
//
// Ciphertext layout: 12-byte random nonce || GCM sealed data. Each ciphertext
// is stored together with the id of the key that produced it, so a key can be
// rotated while old rows remain readable. The caller supplies additional
// authenticated data (AAD) that binds a ciphertext to its row and column, so a
// ciphertext copied to another row fails to decrypt.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrDecrypt is returned for any authentication failure (wrong key, tampered
// ciphertext or wrong AAD). It intentionally carries no detail.
var ErrDecrypt = errors.New("secret decryption failed")

// Box encrypts with the current key and decrypts with any known key.
type Box struct {
	currentID string
	aeads     map[string]cipher.AEAD
}

// KeyID derives a stable, non-secret identifier for a 32-byte key.
func KeyID(key []byte) string {
	sum := sha256.Sum256(append([]byte("caldav-carddav-archiver key id\x00"), key...))
	return hex.EncodeToString(sum[:4])
}

// New returns a Box encrypting with current; old keys are only used to decrypt.
func New(current []byte, old ...[]byte) (*Box, error) {
	b := &Box{aeads: map[string]cipher.AEAD{}}
	for i, k := range append([][]byte{current}, old...) {
		if len(k) != 32 {
			return nil, fmt.Errorf("key %d: must be 32 bytes", i)
		}
		block, err := aes.NewCipher(k)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		id := KeyID(k)
		if i == 0 {
			b.currentID = id
		}
		b.aeads[id] = aead
	}
	return b, nil
}

// CurrentKeyID is the id of the key used by Encrypt.
func (b *Box) CurrentKeyID() string { return b.currentID }

// Encrypt seals plaintext bound to aad and returns ciphertext and key id.
func (b *Box) Encrypt(plaintext, aad []byte) (ciphertext []byte, keyID string, err error) {
	aead := b.aeads[b.currentID]
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", err
	}
	return aead.Seal(nonce, nonce, plaintext, aad), b.currentID, nil
}

// Decrypt opens a ciphertext produced by Encrypt under the key keyID.
func (b *Box) Decrypt(ciphertext []byte, keyID string, aad []byte) ([]byte, error) {
	aead, ok := b.aeads[keyID]
	if !ok {
		return nil, fmt.Errorf("secret was encrypted with key id %q, which matches no configured master key", keyID)
	}
	if len(ciphertext) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrDecrypt
	}
	n := aead.NonceSize()
	pt, err := aead.Open(nil, ciphertext[:n], ciphertext[n:], aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// AccountAAD binds a secret to an archive account row and column
// (e.g. column "secret" or "restore_secret").
func AccountAAD(accountID int64, column string) []byte {
	return fmt.Appendf(nil, "archive_accounts:%d:%s", accountID, column)
}

// ServerAAD binds a secret to a source_servers row and column
// ("api_key" or "service_secret").
func ServerAAD(serverID int64, column string) []byte {
	return fmt.Appendf(nil, "source_servers:%d:%s", serverID, column)
}

// UserAAD binds a secret to a users row and column (e.g. "totp").
func UserAAD(userID int64, column string) []byte {
	return fmt.Appendf(nil, "users:%d:%s", userID, column)
}
