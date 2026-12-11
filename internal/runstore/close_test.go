package runstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// slotCount reports how many per-run lock slots are live. Read under the same
// mutex the slot bookkeeping uses so the concurrent tests stay race-clean.
func slotCount(s *Store) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.locks)
}

func testRunIDN(n int) string { return fmt.Sprintf("run-%04d-abcd", n) }

// TestClosedStoreRejectsEveryOperation is the falsification case for the
// STORE_CLOSED contract: once the store is closed, a stale handle must never
// reach the closed state root and must never produce an unclassified
// filesystem error.
func TestClosedStoreRejectsEveryOperation(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	if err := s.Close(testBackground); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}

	ops := map[string]func() error{
		"create-run": func() error {
			return s.CreateRun(testBackground, testRecord(t, testRunID))
		},
		"write-record": func() error {
			return s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID))
		},
		"read-record": func() error {
			_, err := s.ReadRecord(testBackground, testRunID)
			return err
		},
		"append-event": func() error {
			return s.AppendEvent(testBackground, testRunID, nil, testEvent(1))
		},
		"read-events": func() error {
			_, err := s.ReadEvents(testBackground, testRunID)
			return err
		},
		"mutate": func() error {
			return s.Mutate(testBackground, testRunID, nil, func(tx *RunTx) error { return nil })
		},
		"repair-ledger": func() error {
			_, err := s.RepairLedger(testBackground, testRunID, nil)
			return err
		},
		"acquire-lease": func() error {
			_, err := s.AcquireLease(testBackground, testRunID, "holder-1", time.Hour)
			return err
		},
		"heartbeat": func() error {
			return s.Heartbeat(testBackground, testRunID, nil, time.Hour)
		},
		"release-lease": func() error {
			return s.ReleaseLease(testBackground, testRunID, nil)
		},
		"with-lock": func() error {
			lock, err := s.WithLock(testBackground, testRunID)
			if err != nil {
				return err
			}
			return lock.Unlock()
		},
	}
	for name, op := range ops {
		requireKind(t, op(), domain.ErrorKindStoreClosed)
		_ = name
	}
}

// TestCloseWaitsForInFlightCriticalSection is the falsification case for the
// drain: if Close closed the state root without waiting, the append already
// inside its critical section would fail on the closed root, so the caller
// would observe a torn critical section. Both the operation and Close must
// succeed.
func TestCloseWaitsForInFlightCriticalSection(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	s.afterAppend = func() error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return nil
	}

	appended := make(chan error, 1)
	go func() {
		appended <- s.AppendEvent(testBackground, testRunID, nil, testEvent(1))
	}()
	// The append is now inside its critical section, so the store has work in
	// flight before Close is called.
	<-entered

	closed := make(chan error, 1)
	go func() { closed <- s.Close(testBackground) }()

	// Let the operation finish only after Close has started waiting.
	close(release)

	if err := <-closed; err != nil {
		t.Fatalf("Close = %v, want nil after draining", err)
	}
	if err := <-appended; err != nil {
		t.Fatalf("in-flight AppendEvent = %v, want nil (Close must have waited for it)", err)
	}
	if err := s.Close(testBackground); err != nil {
		t.Fatalf("second Close = %v, want nil (idempotent)", err)
	}

	// The event is durably readable from a fresh store, so the drained
	// critical section completed and synced rather than being cut in half by
	// the state root closing underneath it.
	verify, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open for verification = %v, want nil", err)
	}
	defer func() { _ = verify.Close(testBackground) }()
	events, err := verify.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents after shutdown = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want exactly seq 1", events)
	}
	if n := slotCount(s); n != 0 {
		t.Fatalf("live lock slots = %d, want 0 after shutdown", n)
	}
}

// TestCloseDeadlineRejectsNewWorkButRetriesClose pins that a Close which
// cannot drain in time fails classified, permanently stops admitting new work,
// and can still finish the drain later. The store never re-opens.
func TestCloseDeadlineRejectsNewWorkButRetriesClose(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	s.afterAppend = func() error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return nil
	}
	appended := make(chan error, 1)
	go func() {
		appended <- s.AppendEvent(testBackground, testRunID, nil, testEvent(1))
	}()
	<-entered

	expired, cancel := context.WithDeadline(testBackground, time.Now().Add(-time.Hour))
	defer cancel()
	requireKind(t, s.Close(expired), domain.ErrorKindTimeout)

	// New work is already rejected, even though the drain has not finished.
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(2)), domain.ErrorKindStoreClosed)
	_, readErr := s.ReadRecord(testBackground, testRunID)
	requireKind(t, readErr, domain.ErrorKindStoreClosed)

	close(release)
	if err := <-appended; err != nil {
		t.Fatalf("in-flight AppendEvent = %v, want nil", err)
	}

	if err := s.Close(testBackground); err != nil {
		t.Fatalf("retried Close = %v, want nil (the drain retries)", err)
	}
	if err := s.Close(testBackground); err != nil {
		t.Fatalf("third Close = %v, want nil (idempotent)", err)
	}
	_, rerr := s.ReadRecord(testBackground, testRunID)
	requireKind(t, rerr, domain.ErrorKindStoreClosed)
}

// TestCloseIsIdempotentUnderConcurrency asserts that concurrent Close calls
// and concurrent operations can only produce success or STORE_CLOSED: a race
// between admitting an operation and draining must never surface as any other
// classified or unclassified error.
func TestCloseIsIdempotentUnderConcurrency(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	const runs = 4
	for i := 1; i <= runs; i++ {
		id := testRunIDN(i)
		if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
			t.Fatalf("seed WriteRecord(%s) = %v, want nil", id, err)
		}
	}

	const closers = 8
	errs := make([]error, runs+closers)
	var wg sync.WaitGroup
	for i := 1; i <= runs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i-1] = s.AppendEvent(testBackground, testRunIDN(i), nil, testEvent(1))
		}(i)
	}
	for i := 0; i < closers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[runs+i] = s.Close(testBackground)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err == nil {
			continue
		}
		var storeErr *Error
		if !errors.As(err, &storeErr) || storeErr.Kind != domain.ErrorKindStoreClosed {
			t.Fatalf("operation %d: err = %v, want nil or %q", i, err, domain.ErrorKindStoreClosed)
		}
	}
	if n := slotCount(s); n != 0 {
		t.Fatalf("live lock slots = %d, want 0 after every run finished", n)
	}
}

// TestLockSlotMapShrinksAfterRunsComplete is the falsification case for the
// slot-map bound: a store that touches many runs must not grow its map by one
// entry per run, or a long-lived owner leaks an entry for every run it ever
// opened.
func TestLockSlotMapShrinksAfterRunsComplete(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	const runs = 24
	for i := 1; i <= runs; i++ {
		id := testRunIDN(i)
		if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
			t.Fatalf("WriteRecord(%s) = %v, want nil", id, err)
		}
		if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err != nil {
			t.Fatalf("AppendEvent(%s) = %v, want nil", id, err)
		}
		if _, err := s.ReadRecord(testBackground, id); err != nil {
			t.Fatalf("ReadRecord(%s) = %v, want nil", id, err)
		}
		if n := slotCount(s); n != 0 {
			t.Fatalf("live lock slots after %d runs = %d, want 0 (the map must shrink)", i, n)
		}
	}
}

// TestSlotLifecycleDiscardsIdleSlots drives the slot bookkeeping directly so
// the two release rules are deterministic without concurrent goroutines: a
// release with nobody waiting discards the slot, and a release with a waiter
// hands the token back instead.
func TestSlotLifecycleDiscardsIdleSlots(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})

	holder := s.acquireSlot(testRunID)
	if n := slotCount(s); n != 1 {
		t.Fatalf("live lock slots after acquireSlot = %d, want 1", n)
	}
	<-holder.ch
	s.markAcquired(holder)

	// Nothing else wants this run, so releasing must discard the slot.
	s.releaseSlot(testRunID, holder)
	if n := slotCount(s); n != 0 {
		t.Fatalf("live lock slots after sole release = %d, want 0", n)
	}

	// With a waiter queued, the slot stays alive and the token is handed back
	// rather than discarded, because the waiter depends on this very slot.
	holder = s.acquireSlot(testRunID)
	<-holder.ch
	s.markAcquired(holder)
	waiter := s.acquireSlot(testRunID)
	s.releaseSlot(testRunID, holder)
	if n := slotCount(s); n != 1 {
		t.Fatalf("live lock slots with a waiter queued = %d, want 1", n)
	}
	select {
	case <-waiter.ch:
		// The token was handed back for the waiter, as required.
	default:
		t.Fatalf("release with a waiter queued did not hand the token back")
	}
	s.abandonSlot(testRunID, waiter)
	if n := slotCount(s); n != 0 {
		t.Fatalf("live lock slots after the last waiter abandoned = %d, want 0", n)
	}
}
