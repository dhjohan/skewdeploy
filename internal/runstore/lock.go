package runstore

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// maxLockTokenBytes bounds the ownership-token read during removal; the token
// is a fixed 32-character hex string, so this is pure defense.
const maxLockTokenBytes = 128

// errReclaimContended marks one reclaim attempt whose lock directory moved
// or reappeared underneath it. The reclaim loop retries against the current
// state instead of treating any particular directory as stale.
var errReclaimContended = errors.New("run lock changed during reclaim")

// reclaimMaxAttempts bounds how many times one reclaim retries after the lock
// directory moved or reappeared underneath it. The bound keeps two
// aggressively contending processes from ping-ponging forever; after it is
// exhausted the caller gets the last classified contention failure.
const reclaimMaxAttempts = 5

// reclaimInterpose, when non-nil, is invoked inside reclaimStaleLockOnce
// immediately after the stale lock directory has been moved aside and before
// the replacement directory is created. Tests use it to pin the interleaving
// in which another acquire observes the moved-aside state; production code
// never sets it. The call runs under the run acquire mutex, so an interposed
// competitor observes a blocked or failed acquire rather than a half-finished
// reclaim.
var reclaimInterpose func()

// lockSlot is the in-process half of one per-run lock: a buffered channel of
// capacity one that holds the single acquisition token. Goroutines using the
// same Store for the same run wait on this channel, so there is no polling and
// no sleep. waiters counts the goroutines queued for this run's slot, and held
// records that a goroutine currently owns the token; a slot is removed from
// the store's slot map only when no waiter is queued and no holder is active,
// so a long-lived store's map is bounded by its concurrency rather than by the
// number of runs it ever touched, and a cancelled waiter can never discard the
// slot out from under a live holder.
type lockSlot struct {
	ch      chan struct{}
	waiters int
	held    bool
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
	// acqMu is the per-run acquire mutex, and it is non-nil only on the
	// lease-acquisition path (withLock with reclaimExpired). That path holds
	// it across the reclaim and the lease install and releases it in Unlock,
	// which the acquire caller runs immediately, so the mutex serialises
	// competing generations without ever being held across a long-lived
	// handle. Every other path leaves it nil, so a public WithLock handle the
	// caller holds for an arbitrary time cannot block a legitimate reclaim.
	// release is nil-safe, so Unlock tolerates the nil case.
	acqMu *acquireMu
	// token is the random ownership token written inside the lock directory
	// at acquisition. Unlock removes the directory only while this token
	// still matches, so a handle can never delete a lock directory that a
	// reclaim installed for someone else.
	token string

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
// handle was released. Removal is ownership-verified: the lock directory is
// removed only while its ownership token still matches this handle's, so a
// stale holder whose lock was reclaimed in the meantime leaves the new
// holder's directory untouched. The cross-process lock directory is released
// first and the in-process token is handed back second, so a waiter never
// observes a stale lock directory. Unlock also retires the in-flight
// admission that WithLock transferred to this handle, so a Close waits for
// the caller's whole critical section rather than only for the acquisition
// itself.
func (l *RunLock) Unlock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true
	err := l.store.removeLockDirIfOwned(l.lockPath, l.token)
	muErr := l.acqMu.release()
	if l.slot != nil {
		l.store.releaseSlot(l.runID, l.slot)
	}
	if l.owned {
		l.store.release()
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return newError(domain.ErrorKindStoreIOFailed, opUnlock, "failed to remove run lock", err)
	}
	if muErr != nil {
		return newError(domain.ErrorKindStoreIOFailed, opUnlock, "failed to release the run acquire mutex", muErr)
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
	lock, err := s.withLock(ctx, id, opLock, true, "", false)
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
//
// Only the lease-acquisition paths (reclaimExpired) take the per-run acquire
// mutex before touching the lock directory, and that path carries the mutex on
// the returned handle until Unlock, so a whole acquire-or-reclaim-and-install
// sequence is one machine-wide critical section per run. Without it, two
// contenders could both validate the same stale directory and both install a
// lease generation: the lock directory alone cannot serialise a rename against
// a concurrent Mkdir. Ordinary operations never take the mutex, so a handle
// they hold for an arbitrary time cannot block a legitimate reclaim.
//
// Every acquired lock directory carries a random ownership token (see
// lockOwnerFileName). An existing lock directory is reclaimed instead of
// reported as contention in exactly one case: holder is the holder of the
// run's live durable lease. The presented lease is the caller's ownership
// proof — the same proof the write fence uses — so the caller is the run's
// true owner, and whoever holds the directory in that moment cannot make
// legitimate use of it (every other writer is fenced). Reclaiming here keeps
// the true owner from being stranded behind a directory a failed contender or
// a crashed predecessor left in the way.
//
// A lock directory in front of a run with no record is deliberately NOT
// reclaimed: a live CreateRun or Mutate critical section legitimately holds
// the lock before any record exists, and the store cannot tell that apart
// from a crashed holder. Such a directory fails closed as STORE_LOCKED; run
// identifiers are generated fresh per invocation, so the affected identifier
// is abandoned rather than blocking anything that matters.
//
// holder is empty for callers without a lease identity (public WithLock,
// reads, run creation). reclaimExpired selects the acquisition semantics:
// true, used by the lease-acquire paths, reclaims the directory when the
// durable lease is absent or expired; false, used by ordinary operations,
// reclaims only a directory orphaned beside the caller's own live lease and
// otherwise fails closed as STORE_LOCKED.
//
// On the reclaimExpired path the acquire mutex is taken before any filesystem
// decision and is carried by the returned handle, so a whole
// acquire-or-reclaim-and-install sequence is one machine-wide critical section
// per run; Unlock is where it is released, after the directory is gone. A
// contended mutex fails fast as STORE_LOCKED, exactly like the directory
// contention it subsumes. The non-reclaimExpired path takes no mutex.
func (s *Store) withLock(ctx context.Context, id, op string, create bool, holder string, reclaimExpired bool) (*RunLock, error) {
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
	fail := func(err error) (*RunLock, error) {
		s.releaseSlot(id, slot)
		return nil, err
	}
	var err error
	if create {
		_, err = s.ensureRunDir(id, op)
	} else {
		_, err = s.requireRunDir(id, op)
	}
	if err != nil {
		return fail(err)
	}
	// The acquire mutex serialises the lease-acquisition critical section, so
	// it is taken only on the paths that may reclaim an expired or absent
	// durable lease (reclaimExpired). Those are the only paths where two
	// processes can race to install a competing lease generation and tear the
	// event ledger. Ordinary operations — public WithLock, reads, Mutate,
	// WriteRecord, Heartbeat, ReleaseLease, resource updates — never take the
	// mutex: a long-held handle from one of those paths must never block a
	// legitimate reclaim, which is exactly the regression the mutex-at-full
	// -lifetime design caused. The mutex is taken after the run directory is
	// known to exist and before any Mkdir or rename inside it, and it is
	// carried by the returned handle only on the acquire path, where the
	// caller unlocks it immediately after installing the lease.
	var mu *acquireMu
	if reclaimExpired {
		var muErr error
		mu, muErr = acquireRunMu(s.root, id)
		if muErr != nil {
			if mu != nil {
				_ = mu.release()
			}
			return fail(acquireRunMuError(op, muErr))
		}
	}
	releaseMu := func() {
		if mu != nil {
			_ = mu.release()
		}
	}
	failWithMu := func(err error) (*RunLock, error) {
		releaseMu()
		s.releaseSlot(id, slot)
		return nil, err
	}
	lp := lockDirPath(id)
	if err := s.root.Mkdir(lp, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			s.releaseSlot(id, slot)
			if holder != "" {
				reclaimable, rerr := s.reclaimDecision(id, op, holder, reclaimExpired)
				if rerr != nil {
					releaseMu()
					return nil, rerr
				}
				if reclaimable {
					// The mutex stays with the reclaim; the caller never
					// sees it. On the non-acquire reclaim path mu is nil and
					// reclaimStaleLock tolerates that.
					return s.reclaimStaleLock(ctx, id, op, holder, mu)
				}
			}
			releaseMu()
			return nil, newError(domain.ErrorKindStoreLocked, op, "run lock is already held", nil)
		}
		return failWithMu(classifyFS(op, err))
	}
	token, terr := randomToken()
	if terr != nil {
		return failWithMu(newError(domain.ErrorKindStoreIOFailed, op, "failed to generate lock token", terr))
	}
	if err := s.writeLockToken(lp, token); err != nil {
		// The directory exists but carries no ownership token. Deleting it
		// here could race a concurrent reclaim into removing a directory
		// that reclaim installed for someone else, so it is left in place:
		// a tokenless directory is reclaimable once the lease lapses and
		// never blocks recovery.
		return failWithMu(newError(domain.ErrorKindStoreIOFailed, op, "failed to write lock ownership token", err))
	}
	return &RunLock{store: s, runID: id, slot: slot, lockPath: lp, token: token, acqMu: mu}, nil
}

// writeLockToken writes one ownership token into a freshly created lock
// directory.
func (s *Store) writeLockToken(lockPath, token string) error {
	f, err := s.root.OpenFile(path.Join(lockPath, lockOwnerFileName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, werr := f.Write([]byte(token)); werr != nil {
		_ = f.Close()
		return werr
	}
	return f.Close()
}

// removeLockDirIfOwned removes one lock directory only while its ownership
// token still matches the token the caller installed at acquisition. A
// directory whose token is missing or foreign belongs to someone else — a
// reclaim replaced it — so it is left untouched: removing it would steal the
// live holder's lock. Removing the directory that the caller just created but
// failed to token-fully is not attempted here for the same reason; tokenless
// directories are reclaimable state, not removal targets.
func (s *Store) removeLockDirIfOwned(lockPath, token string) error {
	f, err := s.root.Open(path.Join(lockPath, lockOwnerFileName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// No token: a foreign or legacy directory. Not ours to remove.
			return nil
		}
		return err
	}
	data, rerr := io.ReadAll(io.LimitReader(f, maxLockTokenBytes))
	closeErr := f.Close()
	if rerr != nil {
		return rerr
	}
	if closeErr != nil && len(data) == 0 {
		return closeErr
	}
	if string(data) != token {
		// The directory now belongs to another holder. Leave it alone.
		return nil
	}
	if err := s.root.Remove(path.Join(lockPath, lockOwnerFileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// The token is gone, so the directory is empty by construction; a
	// failure to remove it (a planted file, or a concurrent reclaim that
	// already moved it) is reported, and a directory that is already gone
	// counts as success.
	return s.root.Remove(lockPath)
}

// holdsLiveLease reports whether the run's durable lease is live and held by
// holder. A read failure is treated as "not the holder": contention stands
// until the record can be read and proves otherwise.
func (s *Store) holdsLiveLease(id, op, holder string) bool {
	rec, err := s.readRecordLocked(id, op)
	if err != nil {
		return false
	}
	return rec.Lease != nil && !rec.Lease.Expired(s.now()) && rec.Lease.Holder == holder
}

// leaseHolderOf extracts the holder identity of a presented lease, or the
// empty string when the caller presents no lease.
func leaseHolderOf(lease *domain.Lease) string {
	if lease == nil {
		return ""
	}
	return lease.Holder
}

// withLockForAcquire acquires the per-run lock for lease acquisition, and is
// the only path that may reclaim a lock directory left by a crashed process.
//
// Reclamation is gated on the durable lease. A valid lease held by someone
// else means a live holder, so the lock is genuine contention and
// STORE_LOCKED stands. An expired or absent lease means the holder is gone,
// because a process holding the lock directory must have installed a valid
// lease before it could write. A valid lease held by the calling holder is
// the exception: every other process is fenced, so no one else can make use
// of the directory they see, and the acquirer reclaims it — this is what
// keeps a lease's own owner from being blocked by a directory a failed
// contender or a crashed predecessor left behind.
//
// Nothing else in the store steals a lock: reads bypass a stale one without
// touching it, and every other write fails fenced.
func (s *Store) withLockForAcquire(ctx context.Context, id, op, holder string) (*RunLock, error) {
	// Acquire paths alone may reclaim a directory left by an expired or
	// absent durable lease; ordinary operations pass reclaimExpired=false
	// and get contention instead. The decision and the reclaim happen
	// inside withLock so the acquire mutex is never released and retaken
	// between them.
	return s.withLock(ctx, id, op, false, holder, true)
}

// reclaimDecision reports whether a caller that found the lock directory
// present may reclaim it. A live lease held by the caller makes the
// directory a stale remnant the caller may clear. With allowExpired — the
// lease-acquisition paths — an expired or absent durable lease likewise
// permits reclaim, because a process holding the lock directory must have
// installed a valid lease before it could write, so a lapsed lease proves
// the holder is gone. A live lease held by anyone else, or an unreadable
// record, fails closed.
func (s *Store) reclaimDecision(id, op, holder string, allowExpired bool) (bool, error) {
	if s.holdsLiveLease(id, op, holder) {
		return true, nil
	}
	if !allowExpired {
		return false, nil
	}
	rec, err := s.readRecordLocked(id, op)
	if err != nil {
		return false, err
	}
	return rec.Lease == nil || rec.Lease.Expired(s.now()), nil
}

// contendedError builds one classified STORE_LOCKED failure that marks the
// reclaim loop for a retry.
func contendedError(op, detail string) error {
	return newError(domain.ErrorKindStoreLocked, op, detail, errReclaimContended)
}

// reclaimStaleLock takes a lock directory whose lease has lapsed. One attempt
// renames the directory aside — which is atomic, so only one contender can
// move any particular directory — creates a fresh one carrying an ownership
// token, and re-checks the durable lease before returning it. If the
// directory moved or reappeared underneath the attempt (a concurrent
// reclaim), the whole acquisition retries against the current state instead
// of assuming any particular directory is stale, bounded by
// reclaimMaxAttempts.
//
// On the lease-acquire path the caller (withLock) holds the acquire mutex and
// passes ownership of it here; it is handed to the returned handle on success
// and released here on failure, so the rename, the replacement mkdir, the
// re-check, and — via the returned handle — the caller's subsequent lease
// install are one critical section. On the non-acquire reclaim path (a live
// lease holder clearing a directory orphaned beside it) mu is nil: lease
// exclusivity already serialises that case, and release is nil-safe.
func (s *Store) reclaimStaleLock(ctx context.Context, id, op, holder string, mu *acquireMu) (*RunLock, error) {
	var lastErr error
	for attempt := 0; attempt < reclaimMaxAttempts; attempt++ {
		lock, err := s.reclaimStaleLockOnce(ctx, id, op, holder)
		if err == nil {
			lock.acqMu = mu
			return lock, nil
		}
		lastErr = err
		if !errors.Is(err, errReclaimContended) {
			_ = mu.release()
			return nil, err
		}
	}
	_ = mu.release()
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, contendedError(op, "run lock contention during reclaim")
}

// reclaimStaleLockOnce performs one reclaim attempt. It returns an error
// wrapping errReclaimContended when the directory moved or reappeared
// underneath it, which the caller retries.
func (s *Store) reclaimStaleLockOnce(ctx context.Context, id, op, holder string) (*RunLock, error) {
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
	if err := s.root.Rename(stale, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The directory this attempt planned to reclaim is gone: another
			// process reclaimed it between the lease read and this rename.
			// Retry against the current state instead of creating a second
			// lock for the same run.
			s.releaseSlot(id, slot)
			return nil, contendedError(op, "lock directory disappeared during reclaim")
		}
		s.releaseSlot(id, slot)
		return nil, classifyFS(op, err)
	}
	if reclaimInterpose != nil {
		// Test hook: the stale directory is now aside and the replacement
		// does not exist yet, the exact interleaving the acquire mutex
		// makes unreachable for a second process.
		reclaimInterpose()
	}
	if err := s.root.Mkdir(stale, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// The path reappeared between this rename and the mkdir: another
			// process is reclaiming too. Retry.
			s.releaseSlot(id, slot)
			return nil, contendedError(op, "lock directory reappeared during reclaim")
		}
		s.releaseSlot(id, slot)
		return nil, classifyFS(op, err)
	}
	token, terr := randomToken()
	if terr != nil {
		s.releaseSlot(id, slot)
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to generate lock token", terr)
	}
	if err := s.writeLockToken(stale, token); err != nil {
		// The fresh directory carries no ownership token. It is left in
		// place rather than deleted: deleting it could race a concurrent
		// reclaim into removing a directory that reclaim installed for
		// someone else, and a tokenless directory is reclaimable state.
		s.releaseSlot(id, slot)
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to write lock ownership token", err)
	}
	// Re-check the durable lease now that this attempt holds the directory:
	// if another writer acquired the run between the lease read and this
	// point, they own it now. Stand down and release exactly what this
	// attempt took, instead of installing a competing generation.
	rec, rerr := s.readRecordLocked(id, op)
	if rerr == nil && rec.Lease != nil && !rec.Lease.Expired(s.now()) && rec.Lease.Holder != holder {
		_ = s.removeLockDirIfOwned(stale, token)
		s.releaseSlot(id, slot)
		return nil, newError(domain.ErrorKindLeaseNotOwned, op, "run lease is held by another holder", nil)
	}
	// The moved-aside directory is empty by construction. Removing it is
	// cleanup, never part of the safety argument, so a failure to remove it
	// does not fail an acquisition that already succeeded.
	_ = s.root.Remove(aside)
	return &RunLock{store: s, runID: id, slot: slot, lockPath: stale, token: token}, nil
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
	lock, err := s.withLock(ctx, id, op, false, "", false)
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

// markAcquired retires one waiter that took the token: it leaves the queued
// count and becomes the slot's holder. The slot stays in the map for as long
// as the holder owns it.
func (s *Store) markAcquired(slot *lockSlot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot.waiters--
	slot.held = true
}

// abandonSlot retires one waiter whose acquisition was cancelled without
// taking the token. The slot is discarded only when no waiter is queued and
// no holder is active; a cancelled waiter must never discard the slot out
// from under a live holder, which would let the next acquisition jump the
// in-process queue and meet the cross-process lock as a spurious
// STORE_LOCKED instead of waiting.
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
	slot.held = false
	if slot.waiters > 0 {
		slot.ch <- struct{}{}
		return
	}
	s.discardIfIdle(id, slot)
}

// discardIfIdle removes a slot with no remaining waiters and no active
// holder. The identity check keeps a stale handle from removing a newer slot
// created for the same run after this one was already discarded.
func (s *Store) discardIfIdle(id string, slot *lockSlot) {
	if slot.waiters > 0 || slot.held {
		return
	}
	if cur, ok := s.locks[id]; ok && cur == slot {
		delete(s.locks, id)
	}
}
