package runstore

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func openTwoStores(t *testing.T) (*Store, *Store) {
	t.Helper()
	root := t.TempDir()
	s1, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open(s1) = %v, want nil", err)
	}
	s2, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open(s2) = %v, want nil", err)
	}
	// Close both stores and remove the run tree explicitly, before TempDir's
	// own RemoveAll walks it. On Windows a directory whose entries were just
	// unlinked can still read as non-empty while the OS unwinds the
	// asynchronous unlink, which makes a bare TempDir cleanup flaky for any
	// test that created durable state. LIFO order runs this first.
	t.Cleanup(func() {
		_ = s1.Close(testBackground)
		_ = s2.Close(testBackground)
		_ = os.RemoveAll(filepath.Join(root, runsDirName))
	})
	return s1, s2
}

func TestCrossStoreLockContention(t *testing.T) {
	t.Parallel()

	s1, s2 := openTwoStores(t)
	id := testRunID

	lock1, err := s1.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("s1.WithLock = %v, want nil", err)
	}
	if lock1.RunID() != id {
		t.Fatalf("RunID() = %q, want %q", lock1.RunID(), id)
	}

	// A second Store instance on the same root must see STORE_LOCKED.
	_, err = s2.WithLock(context.Background(), id)
	requireKind(t, err, domain.ErrorKindStoreLocked)
	requireKind(t, s2.AppendEvent(testBackground, id, nil, testEvent(1)), domain.ErrorKindStoreLocked)

	if err := lock1.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}

	// After release the other store can acquire the lock.
	lock2, err := s2.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("s2.WithLock after release = %v, want nil", err)
	}
	if err := lock2.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}

func TestSameStoreConcurrentAppendersSerializeWithoutSleeps(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	const n = 16

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lock, err := s.WithLock(context.Background(), id)
			if err != nil {
				errs[i] = err
				return
			}
			events, err := s.readEventsLocked(id)
			if err != nil {
				errs[i] = err
				_ = lock.Unlock()
				return
			}
			last := uint64(0)
			if len(events) > 0 {
				last = events[len(events)-1].Seq
			}
			err = s.appendLocked(id, nil, testEvent(last+1), opAppendEvent)
			if uerr := lock.Unlock(); err == nil {
				err = uerr
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("appender %d failed: %v", i, err)
		}
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != n {
		t.Fatalf("len(events) = %d, want %d", len(events), n)
	}
	for i, e := range events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d (contiguous, nonduplicated)", i, e.Seq, i+1)
		}
	}
}

func TestWithLockContextCancelReleasesWaiter(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID

	lock, err := s.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.WithLock(ctx, id)
		done <- err
	}()
	cancel()
	// Blocking channel receive: no sleep, no polling.
	err = <-done
	requireKind(t, err, domain.ErrorKindCancelled)

	// An already-expired deadline classifies as TIMEOUT.
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	_, err = s.WithLock(deadlineCtx, id)
	requireKind(t, err, domain.ErrorKindTimeout)

	// The held lock is unaffected by the cancelled waiter; after Unlock a new
	// acquisition succeeds.
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	lock2, err := s.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("WithLock after cancel = %v, want nil", err)
	}
	if err := lock2.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}

func TestUnlockIdempotentAndNeverRemovesAnotherHoldersLock(t *testing.T) {
	t.Parallel()

	s1, s2 := openTwoStores(t)
	id := testRunID

	lock1, err := s1.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}
	if err := lock1.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	// Duplicate unlock is a no-op.
	if err := lock1.Unlock(); err != nil {
		t.Fatalf("duplicate Unlock = %v, want nil", err)
	}

	// s1 re-acquires the lock with a fresh handle.
	lock1b, err := s1.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("re-WithLock = %v, want nil", err)
	}
	// A stale duplicate unlock of the old handle must not remove the lock
	// now held by the new handle.
	if err := lock1.Unlock(); err != nil {
		t.Fatalf("stale duplicate Unlock = %v, want nil", err)
	}
	_, err = s2.WithLock(context.Background(), id)
	requireKind(t, err, domain.ErrorKindStoreLocked)

	if err := lock1b.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	lock2, err := s2.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("s2.WithLock after release = %v, want nil", err)
	}
	if err := lock2.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}

func TestWithLockRejectsInvalidRunID(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	_, err := s.WithLock(context.Background(), "../escape")
	requireKind(t, err, domain.ErrorKindInvalidRunID)
}
