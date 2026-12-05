// SPDX-License-Identifier: AGPL-3.0-only

// Package scheduler periodically syncs due accounts with bounded parallelism
// and runs manually triggered syncs ("sync now").
package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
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

	once    sync.Once
	mu      sync.Mutex
	active  map[int64]bool // queued or running in this process
	trig    chan int64
	started time.Time
}

func (s *Scheduler) init() {
	s.once.Do(func() {
		s.active = map[int64]bool{}
		s.trig = make(chan int64, 64)
		if s.Tick <= 0 {
			s.Tick = time.Minute
		}
		if s.Concurrency <= 0 {
			s.Concurrency = 1
		}
		if s.Logger == nil {
			s.Logger = slog.Default()
		}
	})
}

// claim marks id active; false if it already was.
func (s *Scheduler) claim(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[id] {
		return false
	}
	s.active[id] = true
	return true
}

func (s *Scheduler) release(id int64) {
	s.mu.Lock()
	delete(s.active, id)
	s.mu.Unlock()
}

// Trigger queues an immediate sync of id. It returns false if the account
// is already queued or running in this process, or the queue is full.
func (s *Scheduler) Trigger(id int64) bool {
	s.init()
	if !s.claim(id) {
		return false
	}
	select {
	case s.trig <- id:
		return true
	default:
		s.release(id)
		return false
	}
}

// Active reports whether id is queued or running in this process.
func (s *Scheduler) Active(id int64) bool {
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[id]
}

// Status is a snapshot for the dashboard.
type Status struct {
	Started     time.Time
	Interval    time.Duration
	Concurrency int
	Active      []int64
}

// Status returns the current state.
func (s *Scheduler) Status() Status {
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Started: s.started, Interval: s.Interval, Concurrency: s.Concurrency}
	for id := range s.active {
		st.Active = append(st.Active, id)
	}
	slices.Sort(st.Active)
	return st
}

// Run blocks until ctx is canceled and all started syncs have returned.
func (s *Scheduler) Run(ctx context.Context) {
	s.init()
	log := s.Logger
	s.mu.Lock()
	s.started = time.Now()
	s.mu.Unlock()
	sem := make(chan struct{}, s.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()

	run := func(id int64) {
		defer wg.Done()
		defer s.release(id)
		if err := s.Sync(ctx, id); err != nil && !errors.Is(err, syncer.ErrBusy) && ctx.Err() == nil {
			log.Error("sync failed", "account", id, "err", err)
		}
	}

	// Random start delay spreads load when many instances restart together.
	wait := time.Duration(rand.Int64N(int64(s.Tick/4) + 1)) //nolint:gosec // jitter, not security
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-s.trig:
			// Manual trigger: wait for a worker slot in the background.
			wg.Add(1)
			go func() {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					wg.Done()
					s.release(id)
					return
				}
				defer func() { <-sem }()
				run(id)
			}()
			continue
		case <-timer.C:
		}
		timer.Reset(s.Tick + time.Duration(rand.Int64N(int64(s.Tick/6)+1))) //nolint:gosec // jitter

		ids, err := s.Source.DueAccounts(ctx, s.Interval)
		if err != nil {
			if ctx.Err() == nil {
				log.Error("scheduler: listing due accounts", "err", err)
			}
			continue
		}
	dispatch:
		for _, id := range ids {
			if !s.claim(id) {
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				s.release(id)
				break dispatch // all workers busy: the rest waits for the next tick
			}
			wg.Add(1)
			go func() {
				defer func() { <-sem }()
				run(id)
			}()
		}
	}
}
