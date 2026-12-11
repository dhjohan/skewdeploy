package runstore

import (
	"context"
	"errors"
	"io/fs"
	"sync"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// lockSlot is the in-process half of one per-run lock: a buffered channel of
// capacity one that holds the single acquisition token. Goroutines using the
// same Store for the same run wait on this channel, so there is no polling and
// no sleep. waiters counts the goroutines that are queued for, or hold, this
// run's slot; a slot with no waiters left is removed from the store's slot
// map so a long-lived store's map is bounded by its concurrency rather than by
// the number of runs it ever touched.
type lockSlot struct {
	ch      chan struct{}
	waiters int
}

// RunLock is a held per-run lock.
//
// The lock is NOT reentrant, and calling a self-locking store method while
// holding it deadlocks the calling goroutine rather than returning an error:
// the in-process half is a single token that this handle already holds, and
// Go cannot attribute a blocked acquisition to a caller. Deadlock is
// recoverable only if the caller passed a context, which is why every public
// method takes one.
//
// Compose durable work with Store.Mutate instead. Never hold this lock while
// closing run resources: a cleanup failure would then block the state machine.
type RunLock struct {
	store    *Store
	runID    string
	slot     *lockSlot
	lockPath string

	mu       sync.Mutex
	released bool
	// owned records that WithLock transferred its in-flight admission to this
	// handle, so Unlock retires it. Locks acquired by the package's own public
	// methods are owned by those methods instead and leave it false, so the
	// admission is retired exactly once.
	owned bool
}

// RunID returns the run identifier this lock is held for.
func (l *RunLock) RunID() string { return l.runID }

// Unlock releases the lock. It is idempotent: a duplicate Unlock is a no-op
// and can never remove a lock directory acquired by another holder after this
// handle was released. The cross-process lock directory is removed first and
// the in-process token is handed back second, so a waiter never observes a
// stale lock directory. Unlock also retires the in-flight admission that
// WithLock transferred to this handle, so a Close waits for the caller's whole
// critical section rather than only for the acquisition itself.
func (l *RunLock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	err := l.store.root.Remove(l.lockPath)
	if l.slot != nil {
		l.store.releaseSlot(l.runID, l.slot)
	}
	if l.owned {
		l.store.release()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return newError(domain.ErrorKindStoreIOFailed, opUnlock, "failed to remove run lock", err)
	}
	return nil
}

// WithLock acquires the per-run lock for runID, waiting without polling until
// the in-process slot is free or ctx is done. After the in-process slot is
// acquired, the cross-process half is the atomic Mkdir of the lock directory:
// if it already exists, the lock is held by another process and STORE_LOCKED
// is returned. The caller must always Unlock, and must not run
// resource-affecting caller code while the lock is held.
func (s *Store) WithLock(ctx context.Context, runID string) (*RunLock, error) {
	if err := s.admit(opLock); err != nil {
		return nil, err
	}
	id, err := validateRunID(opLock, runID)
	if err != nil {
		s.release()
		return nil, err
	}
	lock, err := s.withLock(ctx, id, opLock, true)
	if err != nil {
		s.release()
		return nil, err
	}
	// The handle now carries this admission, so a Close waits for the
	// caller's whole critical section instead of only for the acquisition.
	lock.owned = true
	return lock, nil
}

// withLock is the internal lock acquisition used by every public store
// operation. When create is true the run directory is created if absent;
// read-only operations pass false and fail with RECORD_NOT_FOUND instead.
func (s *Store) withLock(ctx context.Context, id, op string, create bool) (*RunLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, classifyContext(op, err)
	}
	slot := s.acquireSlot(id)
	select {
	case <-slot.ch:
		s.markAcquired(slot)
	case <-ctx.Done():
		s.abandonSlot(id, slot)
		return nil, classifyContext(op, ctx.Err())
	}
	var err error
	if create {
		_, err = s.ensureRunDir(id, op)
	} else {
		_, err = s.requireRunDir(id, op)
	}
	if err != nil {
		s.releaseSlot(id, slot)
		return nil, err
	}
	lp := lockDirPath(id)
	if err := s.root.Mkdir(lp, 0o700); err != nil {
		s.releaseSlot(id, slot)
		if errors.Is(err, fs.ErrExist) {
			return nil, newError(domain.ErrorKindStoreLocked, op, "run lock is already held", nil)
		}
		return nil, classifyFS(op, err)
	}
	return &RunLock{store: s, runID: id, slot: slot, lockPath: lp}, nil
}

// withLockForAcquire acquires the per-run lock for lease acquisition, and is
// the only path that may reclaim a lock directory left by a crashed process.
//
// Reclamation is gated on the durable lease. A valid lease means a live
// holder, so the lock is genuine contention and STORE_LOCKED stands. An
// expired or absent lease means the holder is gone, because a process holding
// the lock directory must have installed a valid lease before it could write.
// Nothing else in the store steals a lock: reads bypass a stale one without
// touching it, and every other write fails fenced.
func (s *Store) withLockForAcquire(ctx context.Context, id, op string) (*RunLock, error) {
	lock, err := s.withLock(ctx, id, op, false)
	if err == nil {
		return lock, nil
	}
	if !hasKind(err, domain.ErrorKindStoreLocked) {
		return nil, err
	}
	rec, rerr := s.readRecordLocked(id, op)
	if rerr != nil {
		return nil, rerr
	}
	if rec.Lease != nil && !rec.Lease.Expired(s.now()) {
		return nil, err
	}
	return s.reclaimStaleLock(ctx, id, op)
}

// reclaimStaleLock takes a lock directory whose lease has lapsed. The stale
// directory is first renamed aside, which is atomic: only one contender can
// move the original, and the others observe it gone. The fresh Mkdir then
// decides the single winner, so two processes that both found the lease
// expired cannot both end up holding the run.
func (s *Store) reclaimStaleLock(ctx context.Context, id, op string) (*RunLock, error) {
	slot := s.acquireSlot(id)
	select {
	case <-slot.ch:
		s.markAcquired(slot)
	case <-ctx.Done():
		s.abandonSlot(id, slot)
		return nil, classifyContext(op, ctx.Err())
	}
	if _, err := s.requireRunDir(id, op); err != nil {
		s.releaseSlot(id, slot)
		return nil, err
	}
	stale := lockDirPath(id)
	aside, err := reclaimedLockPath(id)
	if err != nil {
		s.releaseSlot(id, slot)
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to generate reclaim path", err)
	}
	if err := s.root.Rename(stale, aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.releaseSlot(id, slot)
		return nil, classifyFS(op, err)
	}
	if err := s.root.Mkdir(stale, 0o700); err != nil {
		s.releaseSlot(id, slot)
		if errors.Is(err, fs.ErrExist) {
			return nil, newError(domain.ErrorKindStoreLocked, op, "run lock is already held", nil)
		}
		return nil, classifyFS(op, err)
	}
	// The moved-aside directory is empty by construction. Removing it is
	// cleanup, never part of the safety argument, so a failure to remove it
	// does not fail an acquisition that already succeeded.
	_ = s.root.Remove(aside)
	return &RunLock{store: s, runID: id, slot: slot, lockPath: stale}, nil
}

// readLock acquires the per-run lock for a read-only operation. A lock
// directory backed by a valid lease means a live writer, so the read fails
// with STORE_LOCKED exactly as before. A lock directory whose lease is
// expired or absent is stale by definition, so the read proceeds without it,
// which is what keeps a crashed run inspectable instead of wedged behind its
// own stale lock.
//
// The bypass never mutates and never steals: the stale directory is left in
// place for AcquireLease to reclaim, and a read that finds corruption still
// fails closed. A concurrent live writer can only exist while its lease is
// valid, which is precisely the case that still takes the lock, so the only
// new exposure is reading state a crashed process left behind.
func (s *Store) readLock(ctx context.Context, id, op string) (*RunLock, error) {
	lock, err := s.withLock(ctx, id, op, false)
	if err == nil {
		return lock, nil
	}
	if !hasKind(err, domain.ErrorKindStoreLocked) {
		return nil, err
	}
	rec, rerr := s.readRecordLocked(id, op)
	if rerr != nil {
		return nil, rerr
	}
	if rec.Lease != nil && !rec.Lease.Expired(s.now()) {
		return nil, err
	}
	return nil, nil
}

// acquireSlot registers one waiter for id's in-process slot, creating the
// slot with its acquisition token pre-loaded when no waiter holds it.
func (s *Store) acquireSlot(id string) *lockSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.locks[id]
	if !ok {
		slot = &lockSlot{ch: make(chan struct{}, 1)}
		slot.ch <- struct{}{}
		s.locks[id] = slot
	}
	slot.waiters++
	return slot
}

// markAcquired retires one waiter that took the token. The slot stays in the
// map: its holder owns it until release.
func (s *Store) markAcquired(slot *lockSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.waiters--
}

// abandonSlot retires one waiter whose acquisition was cancelled, discarding
// the slot when it was the last interested goroutine.
func (s *Store) abandonSlot(id string, slot *lockSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.waiters--
	s.discardIfIdle(id, slot)
}

// releaseSlot hands the acquisition token back. Only the current holder calls
// this. When another goroutine is waiting for this run, the token goes back
// into the channel for it; otherwise the slot is discarded, which is what
// keeps the slot map from growing by one entry per run touched.
func (s *Store) releaseSlot(id string, slot *lockSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot.waiters > 0 {
		slot.ch <- struct{}{}
		return
	}
	s.discardIfIdle(id, slot)
}

// discardIfIdle removes a slot with no remaining waiters. The identity check
// keeps a stale handle from removing a newer slot created for the same run
// after this one was already discarded.
func (s *Store) discardIfIdle(id string, slot *lockSlot) {
	if cur, ok := s.locks[id]; ok && cur == slot {
		delete(s.locks, id)
	}
}
