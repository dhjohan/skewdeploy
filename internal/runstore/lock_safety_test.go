package runstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// The tests in this file falsify the lock-safety invariants: a stale holder
// can never remove a live holder's lock directory, a cancelled waiter can
// never discard the slot out from under a live holder, a failed read never
// leaks the lock, and a concurrent reclaim leaves exactly one durable owner
// with every false winner fenced.

// openClockedRoot opens a sequence of stores on one shared root with a common
// manually advanced clock, registering the cleanup order the other multi-store
// helpers use: stores close, then the run tree is removed explicitly before
// TempDir's own RemoveAll walks it (Windows unlink unwind).
func openClockedRoot(t *testing.T) (string, *time.Time, func() *Store) {
	t.Helper()
	root := t.TempDir()
	now := testTime()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(root, runsDirName)) })
	return root, &now, func() *Store {
		t.Helper()
		s, err := Open(root, Options{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("Open = %v, want nil", err)
		}
		t.Cleanup(func() { _ = s.Close(testBackground) })
		return s
	}
}

// TestStaleUnlockCannotRemoveLiveHolderLock pins that a holder whose lease
// lapsed while it still held the lock handle cannot delete the lock
// directory a successful reclaim installed for the new holder. Before the
// ownership token existed, Unlock removed the path unconditionally, so the
// stale unlock deleted the live holder's lock and a third process could
// acquire while the live holder was mid-critical-section.
func TestStaleUnlockCannotRemoveLiveHolderLock(t *testing.T) {
	t.Parallel()

	root, now, newStore := openClockedRoot(t)
	s1 := newStore()
	id := testRunID
	if err := s1.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	if _, err := s1.AcquireLease(testBackground, id, "holder-a", testTTL); err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// The stale holder keeps its lock handle past the lease's expiry.
	stale, err := s1.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("stale WithLock = %v, want nil", err)
	}

	*now = now.Add(2 * testTTL) // the lease lapses; the directory is reclaimable

	s2 := newStore()
	if _, err := s2.AcquireLease(testBackground, id, "holder-b", testTTL); err != nil {
		t.Fatalf("reclaiming AcquireLease = %v, want nil", err)
	}
	live, err := s2.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("live WithLock = %v, want nil", err)
	}

	// The stale holder's unlock must not remove the lock directory the new
	// holder installed: the ownership tokens differ.
	if err := stale.Unlock(); err != nil {
		t.Fatalf("stale Unlock = %v, want nil", err)
	}

	s3 := newStore()
	if _, err := s3.WithLock(testBackground, id); !hasKind(err, domain.ErrorKindStoreLocked) {
		t.Fatalf("WithLock during live hold = %v, want STORE_LOCKED", err)
	}
	if _, lerr := os.Lstat(filepath.Join(runDirOnDisk(root, id), lockDirName)); lerr != nil {
		t.Fatalf("live lock directory vanished after stale unlock: %v", lerr)
	}
	if err := live.Unlock(); err != nil {
		t.Fatalf("live Unlock = %v, want nil", err)
	}
	// After the live holder releases, the lock is acquirable again.
	lock, err := s3.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("WithLock after live release = %v, want nil", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}

// TestConcurrentReclaimYieldsSingleDurableOwner drives the real reclaim
// race: several stores find the same lapsed lease and the same stale lock
// directory and race to acquire. The safety invariants that must hold for
// every interleaving are:
//
//   - the durable record names exactly one holder at the next generation;
//   - the event ledger stays healthy (no duplicate or torn sequences);
//   - every winner that is not the durable holder is fenced on its next
//     write, so no false winner can ever mutate the run.
//
// At least one winner is NOT asserted: under enough simultaneous reclaimers
// a racer can install the record and then have its own audit append rejected
// by a stale sequence read, which fails closed and leaves a durable lease
// that simply expires. That is a liveness outcome, not a safety one, and the
// zero-winner branch below proves it self-heals through the lease TTL.
func TestConcurrentReclaimYieldsSingleDurableOwner(t *testing.T) {
	t.Parallel()

	root, now, newStore := openClockedRoot(t)
	seed := newStore()
	id := testRunID
	if err := seed.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	old, err := seed.AcquireLease(testBackground, id, "holder-seed", testTTL)
	if err != nil {
		t.Fatalf("seed AcquireLease = %v, want nil", err)
	}
	plantStaleLockDir(t, root, id)
	*now = now.Add(2 * testTTL)

	const n = 8
	stores := make([]*Store, n)
	for i := range stores {
		stores[i] = newStore()
	}

	type result struct {
		holder string
		lease  *domain.Lease
		err    error
	}
	results := make([]result, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			holder := fmt.Sprintf("holder-%d", i)
			<-start
			lease, err := stores[i].AcquireLease(testBackground, id, holder, testTTL)
			results[i] = result{holder: holder, lease: lease, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	// Invariant: the event ledger stayed healthy whatever the race produced.
	if _, err := seed.ReadEvents(testBackground, id); err != nil {
		t.Fatalf("ReadEvents after reclaim race = %v, want a healthy ledger", err)
	}

	rec, err := seed.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Lease == nil {
		t.Fatal("durable record has no lease after a reclaim race")
	}
	if rec.Lease.Generation != old.Generation+1 {
		t.Fatalf("generation = %d, want %d", rec.Lease.Generation, old.Generation+1)
	}
	durableHolder := rec.Lease.Holder
	known := false
	for _, r := range results {
		if r.holder == durableHolder {
			known = true
		}
	}
	if !known {
		t.Fatalf("durable holder %q is not one of the racers", durableHolder)
	}

	winners := 0
	for i, r := range results {
		if r.err != nil {
			continue
		}
		winners++
		if r.holder == durableHolder {
			// The durable holder can still renew its lease.
			if err := stores[i].Heartbeat(testBackground, id, r.lease, testTTL); err != nil {
				t.Fatalf("durable holder Heartbeat = %v, want nil", err)
			}
			continue
		}
		// Invariant: every winner that is not the durable holder is fenced
		// on its next write, by the lease fence or by the lock.
		if err := stores[i].Heartbeat(testBackground, id, r.lease, testTTL); err == nil {
			t.Fatalf("winner %q is not the durable holder yet Heartbeat succeeded", r.holder)
		}
	}

	if winners == 0 {
		// The rare liveness outcome: a racer installed the record but its
		// own audit append failed closed, so nobody holds the lease. It
		// must self-heal through the TTL: once it lapses, a fresh
		// acquisition succeeds and moves the generation forward.
		t.Logf("reclaim race produced no winner; verifying TTL self-healing")
		*now = now.Add(2 * testTTL)
		healer := newStore()
		lease, err := healer.AcquireLease(testBackground, id, "holder-healer", testTTL)
		if err != nil {
			t.Fatalf("post-expiry AcquireLease = %v, want nil", err)
		}
		if lease.Generation != rec.Lease.Generation+1 {
			t.Fatalf("post-expiry generation = %d, want %d", lease.Generation, rec.Lease.Generation+1)
		}
	}
}

// TestCancelledWaiterKeepsHolderSlot pins that a waiter cancelled before
// taking the token never discards the slot out from under a live holder.
// Before the holder was counted separately, the cancelled waiter drove the
// wait count to zero and the slot was deleted, so the next acquisition jumped
// the in-process queue and met the cross-process lock as a spurious
// STORE_LOCKED instead of waiting.
func TestCancelledWaiterKeepsHolderSlot(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	seedRunRecord(t, s)

	holder, err := s.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(testBackground)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := s.WithLock(ctx, id)
		waiterDone <- err
	}()
	cancel()
	if err := <-waiterDone; !hasKind(err, domain.ErrorKindCancelled) {
		t.Fatalf("cancelled waiter = %v, want CANCELLED", err)
	}

	// The holder's slot must survive the cancelled waiter.
	s.mu.Lock()
	slot, ok := s.locks[id]
	s.mu.Unlock()
	if !ok || !slot.held {
		t.Fatalf("cancelled waiter discarded the holder's slot (present=%v)", ok)
	}

	// After the holder releases, the next acquisition succeeds through the
	// queue handoff.
	if err := holder.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	lock, err := s.WithLock(testBackground, id)
	if err != nil {
		t.Fatalf("WithLock after cancelled waiter = %v, want nil", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}

// TestReadResourcesReleasesLockOnMissingRecord pins that the resource read
// releases its lock on the error path. Leaking it wedged every later
// operation on the run in the same store (the in-process token is never
// returned) and left the cross-process directory on disk — exactly the
// damaged-state recovery scenario the read exists for.
func TestReadResourcesReleasesLockOnMissingRecord(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	seedRunRecord(t, s)
	if err := os.Remove(filepath.Join(runDirOnDisk(root, id), recordFileName)); err != nil {
		t.Fatalf("Remove(run.json) = %v, want nil", err)
	}

	if _, err := s.ReadResources(testBackground, id); err == nil {
		t.Fatal("ReadResources = nil, want an error for a missing record")
	}

	s.mu.Lock()
	slot := s.locks[id]
	s.mu.Unlock()
	if slot != nil {
		t.Fatalf("ReadResources leaked the in-process lock slot (held=%v waiters=%d)", slot.held, slot.waiters)
	}
	if _, err := os.Lstat(filepath.Join(runDirOnDisk(root, id), lockDirName)); err == nil {
		t.Fatal("ReadResources leaked the cross-process lock directory")
	} else if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Lstat(lock) = %v, want ErrNotExist", err)
	}

	// The store remains usable for the run: the record can be written again.
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("WriteRecord after failed ReadResources = %v, want nil", err)
	}
}

// TestTrueLeaseOwnerReclaimsLockLeftByFailedContender pins that the holder
// of a live lease is never stranded behind a lock directory: the presented
// lease is the ownership proof, so the true owner reclaims the directory a
// failed contender or a crashed predecessor left in the way, while a foreign
// process stays locked out by the lease fence.
func TestTrueLeaseOwnerReclaimsLockLeftByFailedContender(t *testing.T) {
	t.Parallel()

	root, now, newStore := openClockedRoot(t)
	s := newStore()
	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, id, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// A failed contender leaves its lock directory in the way while the true
	// owner's lease is live.
	plantStaleLockDir(t, root, id)

	// The true owner's operations reclaim the directory instead of being
	// stranded behind it.
	if err := s.Heartbeat(testBackground, id, lease, testTTL); err != nil {
		t.Fatalf("Heartbeat = %v, want nil", err)
	}
	// AcquireLease and the Heartbeat above each appended an audit event, so
	// the next append continues from the retained sequence.
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if err := s.AppendEvent(testBackground, id, lease, testEvent(uint64(len(events))+1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}

	// A foreign process is still locked out: it cannot acquire over the live
	// lease, whoever holds the directory.
	other := newStore()
	if _, err := other.AcquireLease(testBackground, id, "holder-x", testTTL); !hasKind(err, domain.ErrorKindLeaseNotOwned) {
		t.Fatalf("foreign AcquireLease = %v, want LEASE_NOT_OWNED", err)
	}
	_ = now
}

// TestReclaimExcludesConcurrentAcquire pins the acquire mutex end to end.
// While a reclaim is between renaming the stale directory aside and creating
// its replacement — the exact window that previously let a second acquire
// create a fresh directory and install a competing lease generation — every
// concurrent acquirer must observe the mutex and fail fast as STORE_LOCKED,
// and the ledger must stay contiguous. Before the acquire mutex existed, the
// competitor created its own directory in the gap and both reclaimers
// installed a generation, tearing the event ledger.
func TestReclaimExcludesConcurrentAcquire(t *testing.T) {
	t.Parallel()

	root, now, newStore := openClockedRoot(t)
	seed := newStore()
	id := testRunID
	if err := seed.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	if _, err := seed.AcquireLease(testBackground, id, "holder-seed", testTTL); err != nil {
		t.Fatalf("seed AcquireLease = %v, want nil", err)
	}
	plantStaleLockDir(t, root, id)
	*now = now.Add(2 * testTTL)

	reclaimer := newStore()
	competitor := newStore()

	entered := make(chan struct{})
	constructed := make(chan struct{})
	var once sync.Once
	// The hook is installed on the reclaimer's own store rather than a
	// package global, so the parallel TestTrueLeaseOwnerReclaimsLockLeftByFailedContender
	// reclaiming on its own store never observes it. That previously shared
	// state and caused both a data race and a cross-test hang. The competitor
	// is excluded by the acquire mutex and never reaches this hook.
	reclaimer.reclaimInterpose = func() {
		// Only this reclaimer's reclaim parks; the competitor asserted below
		// must never reach the hook.
		once.Do(func() { close(entered); <-constructed })
	}

	type result struct {
		lease *domain.Lease
		err   error
	}
	claimed := make(chan result, 1)
	go func() {
		lease, err := reclaimer.AcquireLease(testBackground, id, "holder-reclaimer", testTTL)
		claimed <- result{lease: lease, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("reclaimer never reached the interposed reclaim window")
	}
	// The stale directory is aside and the replacement does not exist yet;
	// the reclaim is parked inside the critical section. The competitor must
	// not be able to slip a fresh directory in beside it. The outcome is
	// captured before asserting so the reclaim is always unblocked and the
	// test can never wedge the package teardown.
	_, compErr := competitor.AcquireLease(testBackground, id, "holder-competitor", testTTL)
	close(constructed)

	res := <-claimed
	if !hasKind(compErr, domain.ErrorKindStoreLocked) {
		t.Fatalf("competitor acquire during reclaim = %v, want STORE_LOCKED", compErr)
	}
	if res.err != nil {
		t.Fatalf("reclaim = %v, want nil", res.err)
	}
	if res.lease == nil || res.lease.Generation != 2 {
		t.Fatalf("reclaimed generation = %+v, want generation 2", res.lease)
	}
	if _, err := seed.ReadEvents(testBackground, id); err != nil {
		t.Fatalf("ReadEvents after reclaim race = %v, want a healthy ledger", err)
	}
}
