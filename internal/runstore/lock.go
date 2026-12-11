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
// same Store for the same run wait on this channel, so there is no polling
// and no sleep.
type lockSlot struct {
	ch chan struct{}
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
}

// RunID returns the run identifier this lock is held for.
func (l *RunLock) RunID() string { return l.runID }

// Unlock releases the lock. It is idempotent: a duplicate Unlock is a no-op
// and can never remove a lock directory acquired by another holder after this
// handle was released. The cross-process lock directory is removed first and
// the in-process token is handed back second, so a waiter never observes a
// stale lock directory.
func (l *RunLock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	err := l.store.root.Remove(l.lockPath)
	l.store.releaseSlot(l.slot)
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
	id, err := validateRunID(opLock, runID)
	if err != nil {
		return nil, err
	}
	return s.withLock(ctx, id, opLock, true)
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
		// In-process slot acquired.
	case <-ctx.Done():
		return nil, classifyContext(op, ctx.Err())
	}
	var err error
	if create {
		_, err = s.ensureRunDir(id, op)
	} else {
		_, err = s.requireRunDir(id, op)
	}
	if err != nil {
		s.releaseSlot(slot)
		return nil, err
	}
	lp := lockDirPath(id)
	if err := s.root.Mkdir(lp, 0o700); err != nil {
		s.releaseSlot(slot)
		if errors.Is(err, fs.ErrExist) {
			return nil, newError(domain.ErrorKindStoreLocked, op, "run lock is already held", nil)
		}
		return nil, classifyFS(op, err)
	}
	return &RunLock{store: s, runID: id, slot: slot, lockPath: lp}, nil
}

// acquireSlot returns the per-run in-process slot, creating it with the
// acquisition token pre-loaded.
func (s *Store) acquireSlot(id string) *lockSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.locks[id]
	if !ok {
		slot = &lockSlot{ch: make(chan struct{}, 1)}
		slot.ch <- struct{}{}
		s.locks[id] = slot
	}
	return slot
}

// releaseSlot returns the acquisition token. Only the current holder calls
// this, so the buffered send never blocks.
func (s *Store) releaseSlot(slot *lockSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.ch <- struct{}{}
}
