// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
)

// race runs fn from n goroutines at once and counts the true results.
func race(t *testing.T, n int, fn func() (bool, error)) int {
	t.Helper()
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := fn()
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return int(wins.Load())
}

func TestSingleUseSecondFactorIsAtomic(t *testing.T) {
	ctx := context.Background()
	s := &Store{Pool: dbtest.Pool(t)}
	id, err := s.CreateUser(ctx, "test", User{Username: "u", Role: RoleUser, PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE users SET totp_enabled=true, totp_secret_enc='\x00', totp_key_id='k' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if n := race(t, 8, func() (bool, error) { return s.UseTOTPStep(ctx, id, 100) }); n != 1 {
		t.Errorf("TOTP step accepted %d times, want 1", n)
	}
	if ok, _ := s.UseTOTPStep(ctx, id, 99); ok {
		t.Error("older step accepted after newer one")
	}

	hash := make([]byte, 32)
	if err := s.ReplaceRecoveryCodes(ctx, "test", id, [][]byte{hash}); err != nil {
		t.Fatal(err)
	}
	if n := race(t, 8, func() (bool, error) { return s.UseRecoveryCode(ctx, "test", id, hash) }); n != 1 {
		t.Errorf("recovery code accepted %d times, want 1", n)
	}
}
