// SPDX-License-Identifier: AGPL-3.0-only

// Package scheduler periodically syncs due accounts with bounded parallelism.
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

// Source lists due account ids.
type Source interface {
	DueAccounts(ctx context.Context, def time.Duration) ([]int64, error)
}

// SyncFunc syncs one account.
type SyncFunc func(ctx context.Context, accountID int64) error

// Scheduler checks for due accounts every Tick (+ jitter).
type Scheduler struct {
	Source      Source
	Sync        SyncFunc
	Interval    time.Duration // global default sync interval
	Concurrency int
	Tick        time.Duration // default 1m
	Logger      *slog.Logger
}

// Run blocks until ctx is canceled and all started syncs have returned.
func (s *Scheduler) Run(ctx context.Context) {
	if s.Tick <= 0 {
		s.Tick = time.Minute
	}
	if s.Concurrency <= 0 {
		s.Concurrency = 1
	}
	log := s.Logger
	if log == nil {
		log = slog.Default()
	}
	sem := make(chan struct{}, s.Concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	running := map[int64]bool{}
	defer wg.Wait()

	// Random start delay spreads load when many instances restart together.
	wait := time.Duration(rand.Int64N(int64(s.Tick/4) + 1)) //nolint:gosec // jitter, not security
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = s.Tick + time.Duration(rand.Int64N(int64(s.Tick/6)+1)) //nolint:gosec // jitter

		ids, err := s.Source.DueAccounts(ctx, s.Interval)
		if err != nil {
			if ctx.Err() == nil {
				log.Error("scheduler: listing due accounts", "err", err)
			}
			continue
		}
	dispatch:
		for _, id := range ids {
			mu.Lock()
			busy := running[id]
			mu.Unlock()
			if busy {
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				break dispatch // all workers busy: the rest waits for the next tick
			}
			mu.Lock()
			running[id] = true
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem; mu.Lock(); delete(running, id); mu.Unlock() }()
				if err := s.Sync(ctx, id); err != nil && !errors.Is(err, syncer.ErrBusy) && ctx.Err() == nil {
					log.Error("scheduled sync failed", "account", id, "err", err)
				}
			}()
		}
	}
}
