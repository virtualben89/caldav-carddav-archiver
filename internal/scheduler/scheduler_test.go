// SPDX-License-Identifier: AGPL-3.0-only

package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSource reports accounts as due until they have been synced once.
type fakeSource struct {
	mu   sync.Mutex
	ids  []int64
	done map[int64]bool
}

func (f *fakeSource) DueAccounts(context.Context, time.Duration) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for _, id := range f.ids {
		if !f.done[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func TestSchedulerConcurrencyAndShutdown(t *testing.T) {
	var cur, peak atomic.Int32
	var mu sync.Mutex
	calls := map[int64]int{}
	release := make(chan struct{})
	src := &fakeSource{ids: []int64{1, 2, 3, 4, 5}, done: map[int64]bool{}}
	s := &Scheduler{
		Source:      src,
		Concurrency: 2,
		Tick:        5 * time.Millisecond,
		Sync: func(ctx context.Context, id int64) error {
			n := cur.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			mu.Lock()
			calls[id]++
			mu.Unlock()
			select {
			case <-release:
			case <-ctx.Done():
			}
			src.mu.Lock()
			src.done[id] = true
			src.mu.Unlock()
			cur.Add(-1)
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	time.Sleep(50 * time.Millisecond) // many ticks while workers are blocked
	if p := peak.Load(); p != 2 {
		t.Fatalf("peak concurrency %d, want 2", p)
	}
	mu.Lock()
	for id, n := range calls {
		if n != 1 {
			t.Errorf("account %d started %d times while still running", id, n)
		}
	}
	mu.Unlock()
	close(release)
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	if len(calls) != 5 {
		t.Errorf("not all accounts synced: %v", calls)
	}
	for id, n := range calls {
		if n != 1 {
			t.Errorf("account %d synced %d times", id, n)
		}
	}
	mu.Unlock()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not stop")
	}
}

func TestTrigger(t *testing.T) {
	started := make(chan int64, 4)
	release := make(chan struct{})
	s := &Scheduler{
		Source:      &fakeSource{done: map[int64]bool{}},
		Concurrency: 1,
		Tick:        time.Hour,
		Sync: func(ctx context.Context, id int64) error {
			started <- id
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		},
	}
	if !s.Trigger(7) {
		t.Fatal("first trigger rejected")
	}
	if s.Trigger(7) || !s.Active(7) {
		t.Fatal("duplicate trigger accepted or not active")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	if id := <-started; id != 7 {
		t.Fatal(id)
	}
	if !s.Trigger(8) { // queued behind the single worker
		t.Fatal("second account rejected")
	}
	if st := s.Status(); len(st.Active) != 2 {
		t.Fatalf("status %+v", st)
	}
	close(release)
	if id := <-started; id != 8 {
		t.Fatal(id)
	}
	cancel()
	<-done
	if s.Active(7) || s.Active(8) {
		t.Fatal("still active after finish")
	}
}
