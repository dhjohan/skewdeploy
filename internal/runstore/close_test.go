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
		"reclaim-lease": func() error {
			_, _, err := s.ReclaimLease(testBackground, testRunID, "holder-1", time.Hour)
			return err
		},
		"heartbeat": func() error {
			return s.Heartbeat(testBackground, testRunID, nil, time.Hour)
		},
		"release-lease": func() error {
			return s.ReleaseLease(testBackground, testRunID, nil)
		},
		"add-resource": func() error {
			return s.AddResource(testBackground, testRunID, nil, testLedgerResource(t))
		},
		"remove-resource": func() error {
			return s.RemoveResource(testBackground, testRunID, nil, "volume:0123456789abcdef",
				testTime().Add(time.Minute), true, nil)
		},
		"read-resources": func() error {
			_, err := s.ReadResources(testBackground, testRunID)
			return err
		},
		"tx-write-resources": func() error {
			return s.Mutate(testBackground, testRunID, nil, func(tx *RunTx) error {
				return tx.WriteResources(nil)
			})
		},
		"with-lock": func() error {
			lock, err := s.WithLock(testBackground, testRunID)
			if err != nil {
				return err
			}
			return lock.Unlock()
		},
		"list-runs": func() error {
			_, err := s.ListRuns(testBackground)
			return err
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
	// flight before Close is called. Fail fast if it errors before the hook,
	// instead of hanging on a channel only the success path signals.
	select {
	case <-entered:
	case err := <-appended:
		t.Fatalf("append failed before reaching the hooked boundary: %v", err)
	}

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
	select {
	case <-entered:
	case err := <-appended:
		t.Fatalf("append failed before reaching the hooked boundary: %v", err)
	}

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

// TestAdmissionIsBalancedAcrossPublicAPI is the architectural guard for the
// in-flight accounting Close depends on: every public operation must retire
// its admission exactly once, on success and on failure. An unbalanced
// admission either deadlocks the next Close or lets a Close retire someone
// else's work — the double-release defect this guards against.
func TestAdmissionIsBalancedAcrossPublicAPI(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	balanced := func(stage string) {
		t.Helper()
		s.mu.Lock()
		n := s.inflight
		s.mu.Unlock()
		if n != 0 {
			t.Fatalf("in-flight operations after %s = %d, want 0 (the admission must be retired exactly once)", stage, n)
		}
	}

	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	balanced("WriteRecord")
	if _, err := s.ReadRecord(testBackground, testRunID); err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	balanced("ReadRecord")
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	balanced("AppendEvent")
	if _, err := s.ReadEvents(testBackground, testRunID); err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	balanced("ReadEvents")
	if err := s.Mutate(testBackground, testRunID, nil, func(tx *RunTx) error { return nil }); err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}
	balanced("Mutate")
	if _, err := s.RepairLedger(testBackground, testRunID, nil); err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	balanced("RepairLedger")
	if err := s.AddResource(testBackground, testRunID, nil, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}
	balanced("AddResource")
	if _, err := s.ReadResources(testBackground, testRunID); err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	balanced("ReadResources")
	if err := s.RemoveResource(testBackground, testRunID, nil, testLedgerResource(t).Key,
		testTime().Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource = %v, want nil", err)
	}
	balanced("RemoveResource")
	requireKind(t, s.AddResource(testBackground, testRunIDN(4242), nil, testLedgerResource(t)), domain.ErrorKindRecordNotFound)
	balanced("failed AddResource")
	requireKind(t, s.RemoveResource(testBackground, testRunIDN(4242), nil,
		testLedgerResource(t).Key, testTime(), true, nil), domain.ErrorKindRecordNotFound)
	balanced("failed RemoveResource")
	_, rerr := s.ReadResources(testBackground, testRunIDN(4242))
	requireKind(t, rerr, domain.ErrorKindRecordNotFound)
	balanced("failed ReadResources")

	// A caller-held lock carries its admission until Unlock, not just until
	// the acquisition returns.
	lock, err := s.WithLock(testBackground, testRunID)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}
	s.mu.Lock()
	held := s.inflight
	s.mu.Unlock()
	if held != 1 {
		t.Fatalf("in-flight operations while a RunLock is held = %d, want 1 (Close must wait for the whole critical section)", held)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	balanced("Unlock")
	if err := lock.Unlock(); err != nil {
		t.Fatalf("duplicate Unlock = %v, want nil (idempotent)", err)
	}
	balanced("duplicate Unlock")

	// Failure paths retire their admission too, or a rejected call would
	// wedge the next Close.
	if err := s.CreateRun(testBackground, domain.RunRecord{}); err == nil {
		t.Fatal("CreateRun with an invalid record succeeded")
	}
	balanced("failed CreateRun")
	if err := s.WriteRecord(testBackground, testRunID, nil, domain.RunRecord{}); err == nil {
		t.Fatal("WriteRecord with an invalid record succeeded")
	}
	balanced("failed WriteRecord")
	requireKind(t, s.AppendEvent(testBackground, "run-4242-zzzz", nil, testEvent(1)), domain.ErrorKindRecordNotFound)
	balanced("failed AppendEvent")
	_, err = s.AcquireLease(testBackground, "run-4242-zzzz", testHolder, time.Hour)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
	balanced("failed AcquireLease")
	if _, _, err := s.ReclaimLease(testBackground, "run-4242-zzzz", testHolder, time.Hour); err == nil {
		t.Fatal("ReclaimLease on a missing run succeeded")
	}
	balanced("failed ReclaimLease")
	requireKind(t, s.Heartbeat(testBackground, "run-4242-zzzz", nil, time.Hour), domain.ErrorKindRecordNotFound)
	balanced("failed Heartbeat")
	requireKind(t, s.ReleaseLease(testBackground, "run-4242-zzzz", nil), domain.ErrorKindRecordNotFound)
	balanced("failed ReleaseLease")
	if _, err := s.WithLock(testBackground, "../escape"); err == nil {
		t.Fatal("WithLock with an invalid run id succeeded")
	}
	balanced("failed WithLock")

	if err := s.Close(testBackground); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	balanced("Close")
	// A rejected operation on a closed store never increments the counter.
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(2)), domain.ErrorKindStoreClosed)
	balanced("operation after Close")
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
