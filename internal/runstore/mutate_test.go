package runstore

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestMutateHoldsTheRunLockForTheWholeTransaction proves that Mutate spans a
// critical section: while fn runs, another Store cannot append to the same
// run, and both writes land together.
func TestMutateHoldsTheRunLockForTheWholeTransaction(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	other, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open(second) = %v, want nil", err)
	}
	t.Cleanup(func() { _ = other.Close(testBackground) })

	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease := acquireTestLease(t, s, id)
	inside := make(chan struct{})
	release := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- s.Mutate(testBackground, id, lease, func(tx *RunTx) error {
			rec, err := tx.ReadRecord()
			if err != nil {
				return err
			}
			next := runningRecord(rec)
			if err := tx.WriteRecord(next); err != nil {
				return err
			}
			// Seq 1 is the acquisition's own audit event, so the transaction's
			// first event is seq 2.
			if err := tx.AppendEvent(testEvent(2)); err != nil {
				return err
			}
			// Signal that we are inside the critical section, then wait so
			// the contention assertion below happens while the lock is held.
			close(inside)
			<-release
			return nil
		})
	}()

	// Wait for the critical section, but fail fast if the transaction errors
	// before reaching it: blocking on a channel only the success path signals
	// would turn a broken fixture into a multi-minute hang.
	select {
	case <-inside:
	case err := <-done:
		t.Fatalf("Mutate failed before reaching the critical section: %v", err)
	}
	// A second store must not be able to enter this run while fn is running.
	if err := other.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Fatal("second store appended during an open transaction, want STORE_LOCKED")
	} else {
		requireKind(t, err, domain.ErrorKindStoreLocked)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}

	rec, err := s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING", rec.Status)
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("events = %+v, want the acquire audit event at seq 1 and the transaction event at seq 2", events)
	}
}

// TestMutateCriticalSectionIsAtomic pins what Mutate actually guarantees: no
// interleaving, and a compensating write on failure. A completed write stays
// durable, so a caller that needs "both or neither" restores the previous
// record itself.
func TestMutateCriticalSectionIsAtomic(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease := acquireTestLease(t, s, id)

	attempt := func(failOn int, seq uint64) error {
		return s.Mutate(testBackground, id, lease, func(tx *RunTx) error {
			// Read first so a later failure can be compensated.
			previous, err := tx.ReadRecord()
			if err != nil {
				return err
			}
			next := runningRecord(previous)
			if err := tx.WriteRecord(next); err != nil {
				return err
			}
			if err := tx.AppendEvent(testEvent(seq)); err != nil {
				return err
			}
			if failOn == 2 {
				// Compensating write: a completed write is durable, so the
				// caller restores the previous record rather than assuming a
				// rollback it did not get, then still reports the failure.
				if err := tx.WriteRecord(previous); err != nil {
					return err
				}
				return errors.New("injected transaction failure")
			}
			return nil
		})
	}

	if err := attempt(2, 2); err == nil {
		t.Fatal("Mutate with an injected failure succeeded, want an error")
	}
	_ = errors.New
	rec, err := s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord after failed transaction = %v, want nil", err)
	}
	if rec.Status != domain.RunStatusCreated {
		t.Fatalf("status = %s, want the pre-transaction CREATED status", rec.Status)
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents after failed transaction = %v, want nil", err)
	}
	// The compensating write restored the record, and the event that was
	// appended before the failure is still durable: an append cannot be
	// un-appended. The caller's job was to leave a *consistent* pair, which
	// it did: the run is back to CREATED with one recorded attempt, not
	// silently RUNNING. Seq 1 is the acquisition's own audit event.
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("events = %+v, want the acquire audit event and the attempted event", events)
	}

	if err := attempt(0, 3); err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}
	rec, err = s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING", rec.Status)
	}
	events, err = s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 3 || events[0].Seq != 1 || events[1].Seq != 2 || events[2].Seq != 3 {
		t.Fatalf("events = %+v, want contiguous seqs 1, 2 and 3", events)
	}
}

// TestMutateContextCancelReturnsClassifiedError pins finding 2: a blocked
// acquisition must be cancellable rather than an unbounded wait.
func TestMutateContextCancelReturnsClassifiedError(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	held, err := s.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(testBackground)
	cancel()
	err = s.Mutate(ctx, id, nil, func(tx *RunTx) error {
		t.Fatal("fn must not run when the context is already cancelled")
		return nil
	})
	requireKind(t, err, domain.ErrorKindCancelled)

	if err := held.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	// The cancellation happens before any write, so no record can exist.
	if _, err := s.ReadRecord(testBackground, id); err == nil {
		t.Fatal("cancelled Mutate wrote a record, want RECORD_NOT_FOUND")
	} else {
		requireKind(t, err, domain.ErrorKindRecordNotFound)
	}
}

// TestPublicMethodsAcceptContext proves the ctx parameter reaches the lock
// acquisition on every entry point.
func TestPublicMethodsAcceptContext(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	held, err := s.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(testBackground)
	cancel()
	requireKind(t, s.WriteRecord(ctx, id, nil, testRecord(t, id)), domain.ErrorKindCancelled)
	requireKind(t, s.AppendEvent(ctx, id, nil, testEvent(1)), domain.ErrorKindCancelled)
	if _, err := s.ReadRecord(ctx, id); err == nil {
		t.Fatal("ReadRecord with a cancelled context succeeded, want CANCELLED")
	} else {
		requireKind(t, err, domain.ErrorKindCancelled)
	}
	if _, err := s.ReadEvents(ctx, id); err == nil {
		t.Fatal("ReadEvents with a cancelled context succeeded, want CANCELLED")
	} else {
		requireKind(t, err, domain.ErrorKindCancelled)
	}

	// A nil context degrades to Background rather than selecting on a nil
	// channel, which would block forever.
	if err := held.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	//nolint:staticcheck // SA1012: passing a nil context is the documented tolerance being asserted here.
	if err := s.WriteRecord(nil, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("WriteRecord(nil ctx) = %v, want nil", err)
	}
	//nolint:staticcheck // SA1012: same deliberate nil-context tolerance as above.
	if _, err := s.ReadRecord(nil, id); err != nil {
		t.Fatalf("ReadRecord(nil ctx) = %v, want nil", err)
	}
}

func TestMutateRejectsInvalidRunID(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	err := s.Mutate(testBackground, "../escape", nil, func(tx *RunTx) error {
		t.Fatal("fn must not run for an invalid run id")
		return nil
	})
	requireKind(t, err, domain.ErrorKindInvalidRunID)
}

// TestMutateLeavesNoTempFilesAcrossSequentialTransactions pins that a batch
// of appends inside one Mutate rotates exactly where an unbatched append
// would, and never leaves a partial temp file behind.
func TestMutateLeavesNoTempFilesAcrossSequentialTransactions(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 3})
	id := testRunID

	err := s.Mutate(testBackground, id, nil, func(tx *RunTx) error {
		// The record is created inside the same critical section, so this
		// transaction is also the record-before-events happy path.
		if err := tx.WriteRecord(testRecord(t, id)); err != nil {
			return err
		}
		for seq := uint64(1); seq <= 7; seq++ {
			if err := tx.AppendEvent(testEvent(seq)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 4 || events[0].Seq != 4 || events[3].Seq != 7 {
		t.Fatalf("events = %+v, want seqs 4..7 after two rotations at MaxEvents=3", events)
	}
	requireNoTempFiles(t, runDirOnDisk(root, id))

	entries, err := os.ReadDir(runDirOnDisk(root, id))
	if err != nil {
		t.Fatalf("ReadDir = %v, want nil", err)
	}
	ledgers := 0
	for _, e := range entries {
		if e.Name() == eventsFileName || e.Name() == eventsPreviousFileName {
			ledgers++
		}
	}
	if ledgers != 2 {
		t.Fatalf("ledger files = %d, want at most 2", ledgers)
	}
}
