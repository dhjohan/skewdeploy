package runstore

import (
	"context"
	"fmt"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// fencedWriteGuard is the single ownership check every mutating operation
// passes through. durable is the lease stored in the run's record, presented
// is the lease the caller claims to hold, and now comes from the store clock.
//
// The rules:
//   - No durable lease: only an unleased caller may write. A presented lease
//     the record does not know about is stale, so a holder whose lease was
//     released cannot keep writing.
//   - Durable lease present: the caller must present that exact lease, same
//     holder and same generation, unexpired. Anything else is a foreign
//     holder, a zombie from an earlier generation, or a lapsed lease, and
//     none of them may write.
//
// The generation, not the holder string, is the fencing token: a new process
// reusing a dead process's holder name still has to acquire a new generation,
// and the old generation is stale from that moment on.
func fencedWriteGuard(durable, presented *domain.Lease, now time.Time, op string) error {
	if durable == nil {
		if presented != nil {
			return newError(domain.ErrorKindStaleLease, op, "run has no lease for the presented generation", nil)
		}
		return nil
	}
	if presented == nil {
		return newError(domain.ErrorKindLeaseNotOwned, op, "run is leased; the current lease is required", nil)
	}
	if presented.Generation != durable.Generation {
		return newError(domain.ErrorKindStaleLease, op, "lease generation is stale", nil)
	}
	if presented.Holder != durable.Holder {
		return newError(domain.ErrorKindLeaseNotOwned, op, "lease is held by another holder", nil)
	}
	if durable.Expired(now) {
		return newError(domain.ErrorKindLeaseExpired, op, "lease has expired; reacquire before writing", nil)
	}
	return nil
}

// checkRecordLeaseTransition constrains how a record write may change the
// lease. AcquireLease is the only operation that installs or reclaims a
// lease, so a plain record write may only refresh the lease it already holds
// or clear it. It can never mint a new generation, hand the run to another
// holder, or install a lease on an unleased run; otherwise a caller could
// bypass the acquire path's generation and audit-trail discipline by writing
// a crafted record.
func checkRecordLeaseTransition(durable, next *domain.Lease, op string) error {
	switch {
	case durable == nil && next == nil:
		return nil
	case durable == nil:
		return newError(domain.ErrorKindInvalidLease, op, "installing a lease requires AcquireLease", nil)
	case next == nil:
		// Clearing the lease. Ownership was already proven by the guard, and
		// domain validation restricts which statuses may go lease-free.
		return nil
	case next.Generation < durable.Generation:
		return newError(domain.ErrorKindStaleLease, op, "record write would lower the lease generation", nil)
	case next.Generation > durable.Generation:
		return newError(domain.ErrorKindInvalidLease, op, "changing the lease generation requires AcquireLease", nil)
	case next.Holder != durable.Holder:
		return newError(domain.ErrorKindLeaseNotOwned, op, "record write would transfer the lease", nil)
	}
	return nil
}

// writeRecordGuardedLocked checks that the durable record is not terminal,
// then checks ownership and the lease transition against it, then performs
// the atomic record write.
//
// The terminal check is what upholds the "terminal is immutable" invariant on
// the record write path, the same way the event append path carries
// assertEventAppendable and the resource path carries assertLedgerWritable. A
// terminal record carries no lease, so without this check a caller presenting
// a nil lease passes the fence and can overwrite a finished run, resurrecting
// it. Writing a terminal record while the durable record is non-terminal is
// the ordinary terminal transition and stays allowed.
func (s *Store) writeRecordGuardedLocked(id string, lease *domain.Lease, rec domain.RunRecord, payload []byte, op string) error {
	durableRec, err := s.readRecordLocked(id, op)
	var durable *domain.Lease
	if err != nil {
		if !hasKind(err, domain.ErrorKindRecordNotFound) {
			return err
		}
		// The run has no record yet: an unleased run, and no terminal record
		// to protect.
	} else {
		if durableRec.Status.IsTerminal() {
			return newError(domain.ErrorKindTerminalImmutable, op, "terminal run record is immutable", nil)
		}
		durable = durableRec.Lease
	}
	if err := fencedWriteGuard(durable, lease, s.now(), op); err != nil {
		return err
	}
	if err := checkRecordLeaseTransition(durable, rec.Lease, op); err != nil {
		return err
	}
	return s.writeRecordLocked(id, payload)
}

// AcquireLease takes ownership of a live run, installing a new lease
// generation in the run's record. It is the only operation that installs or
// reclaims a lease, and the only operation that may reclaim a lock directory
// left behind by a crashed process.
//
// Acquiring from a holder whose lease is still valid fails with
// LEASE_NOT_OWNED. Acquiring when no lease exists, or when the stored lease
// has expired, succeeds with generation = previous + 1, so every writer still
// holding an earlier generation is fenced out with STALE_LEASE from that
// moment on. Re-acquiring as the same live holder is an idempotent no-op that
// returns the existing lease, which makes a retried acquire safe.
//
// The record write and the LEASE_RECLAIMED / LEASE_ACQUIRED audit events
// happen in one critical section. The record is the source of truth for
// ownership; the events are its audit trail, so a crash between them loses
// audit lines, never ownership.
func (s *Store) AcquireLease(ctx context.Context, runID, holder string, ttl time.Duration) (*domain.Lease, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opAcquireLease); err != nil {
		return nil, err
	}
	defer s.release()
	id, err := validateRunID(opAcquireLease, runID)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		return nil, newError(domain.ErrorKindInvalidLease, opAcquireLease, "lease TTL must be positive", nil)
	}
	lock, err := s.withLockForAcquire(ctx, id, opAcquireLease, holder)
	if err != nil {
		return nil, err
	}
	lease, _, aerr := s.acquireLeaseLocked(id, holder, ttl, false)
	uerr := lock.Unlock()
	if aerr != nil {
		return nil, aerr
	}
	return lease, uerr
}

// ReclaimLease is the crash-recovery counterpart of AcquireLease: it installs
// a new lease generation and repairs a ledger tail torn by the crash, in one
// critical section.
//
// The order matters. A plain AcquireLease appends its audit events, which it
// cannot do while the ledger is torn, so a crashed run with a torn tail can
// never be acquired that way. ReclaimLease installs the new lease first,
// which makes the repair fenced to the new holder, then repairs, and only
// then appends the audit events to a healthy ledger. The report tells the
// operator exactly what the crash cost: how many tail bytes were dropped and
// which sequence number is retained.
//
// Re-acquiring as the same live holder still repairs the tail, so calling
// this on a healthy run is an idempotent no-op that reports zero truncation.
func (s *Store) ReclaimLease(ctx context.Context, runID, holder string, ttl time.Duration) (*domain.Lease, LedgerRepair, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opAcquireLease); err != nil {
		return nil, LedgerRepair{}, err
	}
	defer s.release()
	id, err := validateRunID(opAcquireLease, runID)
	if err != nil {
		return nil, LedgerRepair{}, err
	}
	if ttl <= 0 {
		return nil, LedgerRepair{}, newError(domain.ErrorKindInvalidLease, opAcquireLease, "lease TTL must be positive", nil)
	}
	lock, err := s.withLockForAcquire(ctx, id, opAcquireLease, holder)
	if err != nil {
		return nil, LedgerRepair{}, err
	}
	lease, repair, aerr := s.acquireLeaseLocked(id, holder, ttl, true)
	uerr := lock.Unlock()
	if aerr != nil {
		return nil, LedgerRepair{}, aerr
	}
	return lease, repair, uerr
}

// acquireLeaseLocked performs the acquisition while the per-run lock is held.
// When repairTail is true it also repairs a crash-torn ledger after the new
// lease is installed and before the audit events are appended, because those
// events cannot be appended to a torn ledger. The returned report is zero
// when no repair was requested or needed.
func (s *Store) acquireLeaseLocked(id, holder string, ttl time.Duration, repairTail bool) (*domain.Lease, LedgerRepair, error) {
	rec, err := s.readRecordLocked(id, opAcquireLease)
	if err != nil {
		return nil, LedgerRepair{}, err
	}
	if rec.Status.IsTerminal() {
		return nil, LedgerRepair{}, newError(domain.ErrorKindTerminalImmutable, opAcquireLease, "a terminal run cannot be leased", nil)
	}
	now := s.now().UTC()
	if rec.Lease != nil && !rec.Lease.Expired(now) {
		if rec.Lease.Holder == holder {
			existing := *rec.Lease
			if repairTail {
				repair, rerr := s.repairLedgerLocked(id, &existing)
				if rerr != nil {
					return nil, LedgerRepair{}, rerr
				}
				return &existing, repair, nil
			}
			return &existing, LedgerRepair{}, nil
		}
		return nil, LedgerRepair{}, newError(domain.ErrorKindLeaseNotOwned, opAcquireLease, "run lease is held by another holder", nil)
	}

	basis := rec.Lease
	generation := uint64(1)
	reclaimed := false
	if rec.Lease != nil {
		generation = rec.Lease.Generation + 1
		reclaimed = true
	}
	lease := &domain.Lease{
		Holder:          holder,
		AcquiredAt:      now,
		LastHeartbeatAt: now,
		ExpiresAt:       now.Add(ttl),
		Generation:      generation,
	}
	rec.Lease = lease
	rec.UpdatedAt = now
	if err := domain.ValidateRunRecord(rec); err != nil {
		return nil, LedgerRepair{}, newError(kindOfRunError(err), opAcquireLease, "invalid run record", err)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return nil, LedgerRepair{}, newError(domain.ErrorKindStoreIOFailed, opAcquireLease, "failed to encode run record", err)
	}
	if int64(len(payload)) > s.maxRecordBytes {
		return nil, LedgerRepair{}, newError(domain.ErrorKindCaptureLimit, opAcquireLease, "encoded run record exceeds the size bound", nil)
	}
	// Compare-and-swap re-check: the durable lease must still be the exact
	// one this decision was based on. If another writer installed a
	// generation between the read at the top of this function and this
	// write, installing ours would silently overwrite theirs, and the
	// fencing guard cannot distinguish two same-generation writers after
	// the fact. A moved lease fails the acquisition instead.
	recheck, rerr := s.readRecordLocked(id, opAcquireLease)
	if rerr != nil {
		return nil, LedgerRepair{}, rerr
	}
	if !sameLeaseBasis(basis, recheck.Lease, now) {
		if recheck.Lease != nil && recheck.Lease.Holder == holder && !recheck.Lease.Expired(now) {
			// The caller (or a retry of it) already installed a live lease:
			// idempotent success, mirroring the live-same-holder path above.
			existing := *recheck.Lease
			if repairTail {
				repair, rerr := s.repairLedgerLocked(id, &existing)
				if rerr != nil {
					return nil, LedgerRepair{}, rerr
				}
				return &existing, repair, nil
			}
			return &existing, LedgerRepair{}, nil
		}
		if recheck.Lease != nil && !recheck.Lease.Expired(now) {
			return nil, LedgerRepair{}, newError(domain.ErrorKindLeaseNotOwned, opAcquireLease, "run lease is held by another holder", nil)
		}
		return nil, LedgerRepair{}, newError(domain.ErrorKindStaleLease, opAcquireLease, "lease changed during acquisition; retry", nil)
	}
	if err := s.writeRecordLocked(id, payload); err != nil {
		return nil, LedgerRepair{}, err
	}
	var repair LedgerRepair
	if repairTail {
		// The new lease is durable now, so repairing is fenced to this holder
		// and the audit events that follow append to a healthy ledger.
		repair, err = s.repairLedgerLocked(id, lease)
		if err != nil {
			return nil, LedgerRepair{}, err
		}
	}
	if reclaimed {
		if err := s.appendLeaseEventLocked(id, lease, domain.RunEventLeaseReclaimed,
			fmt.Sprintf("lease reclaimed at generation %d after expiry", generation), opAcquireLease); err != nil {
			return nil, LedgerRepair{}, err
		}
	}
	if err := s.appendLeaseEventLocked(id, lease, domain.RunEventLeaseAcquired,
		fmt.Sprintf("lease acquired at generation %d", generation), opAcquireLease); err != nil {
		return nil, LedgerRepair{}, err
	}
	return lease, repair, nil
}

// Heartbeat renews the caller's lease, extending its expiry by ttl and
// appending a LEASE_HEARTBEAT audit event in the same critical section.
//
// A heartbeat never reclaims: if the stored lease belongs to another holder
// or another generation, the caller learns it here as LEASE_NOT_OWNED or
// STALE_LEASE, and if the lease has already lapsed the answer is
// LEASE_EXPIRED. A holder that lost its lease therefore finds out on its next
// heartbeat instead of writing into a run it no longer owns.
func (s *Store) Heartbeat(ctx context.Context, runID string, lease *domain.Lease, ttl time.Duration) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opHeartbeat); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opHeartbeat, runID)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		return newError(domain.ErrorKindInvalidLease, opHeartbeat, "lease TTL must be positive", nil)
	}
	lock, err := s.withLock(ctx, id, opHeartbeat, false, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	herr := s.heartbeatLocked(id, lease, ttl)
	uerr := lock.Unlock()
	if herr != nil {
		return herr
	}
	return uerr
}

// heartbeatLocked performs the renewal while the per-run lock is held.
func (s *Store) heartbeatLocked(id string, lease *domain.Lease, ttl time.Duration) error {
	rec, err := s.readRecordLocked(id, opHeartbeat)
	if err != nil {
		return err
	}
	if rec.Status.IsTerminal() {
		return newError(domain.ErrorKindTerminalImmutable, opHeartbeat, "a terminal run has no lease to renew", nil)
	}
	now := s.now().UTC()
	if err := fencedWriteGuard(rec.Lease, lease, now, opHeartbeat); err != nil {
		return err
	}
	if rec.Lease == nil {
		// The guard admits an unleased caller on an unleased run, but there is
		// nothing to renew: this must be a classified failure, never a nil
		// dereference of the lease the run does not have.
		return newError(domain.ErrorKindLeaseNotOwned, opHeartbeat, "run has no lease to renew", nil)
	}
	renewed := *rec.Lease
	renewed.LastHeartbeatAt = now
	renewed.ExpiresAt = now.Add(ttl)
	rec.Lease = &renewed
	rec.UpdatedAt = now
	if err := domain.ValidateRunRecord(rec); err != nil {
		return newError(kindOfRunError(err), opHeartbeat, "invalid run record", err)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opHeartbeat, "failed to encode run record", err)
	}
	if int64(len(payload)) > s.maxRecordBytes {
		return newError(domain.ErrorKindCaptureLimit, opHeartbeat, "encoded run record exceeds the size bound", nil)
	}
	if err := s.writeRecordLocked(id, payload); err != nil {
		return err
	}
	return s.appendLeaseEventLocked(id, lease, domain.RunEventLeaseHeartbeat,
		fmt.Sprintf("lease heartbeat at generation %d", renewed.Generation), opHeartbeat)
}

// ReleaseLease clears the caller's lease on a run that has not started work.
//
// Finishing a run is not this operation: a run that has left CREATED gives up
// its lease by writing its terminal record, because the domain rules forbid a
// lease on a terminal status and require one on every other live status. That
// single shutdown path is the only way to release a started run, and it is
// fenced by the same guard. Calling ReleaseLease on such a run is an
// INVALID_RECORD pointing at the terminal write.
func (s *Store) ReleaseLease(ctx context.Context, runID string, lease *domain.Lease) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opReleaseLease); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opReleaseLease, runID)
	if err != nil {
		return err
	}
	lock, err := s.withLock(ctx, id, opReleaseLease, false, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	rerr := s.releaseLeaseLocked(id, lease)
	uerr := lock.Unlock()
	if rerr != nil {
		return rerr
	}
	return uerr
}

// releaseLeaseLocked clears the lease while the per-run lock is held.
func (s *Store) releaseLeaseLocked(id string, lease *domain.Lease) error {
	rec, err := s.readRecordLocked(id, opReleaseLease)
	if err != nil {
		return err
	}
	if rec.Status.IsTerminal() {
		return newError(domain.ErrorKindTerminalImmutable, opReleaseLease, "a terminal run has no lease to release", nil)
	}
	now := s.now().UTC()
	if err := fencedWriteGuard(rec.Lease, lease, now, opReleaseLease); err != nil {
		return err
	}
	if rec.Lease == nil {
		// Same reasoning as Heartbeat: an unleased run has nothing to release,
		// and answering with a record write would pretend otherwise.
		return newError(domain.ErrorKindLeaseNotOwned, opReleaseLease, "run has no lease to release", nil)
	}
	if rec.Status != domain.RunStatusCreated {
		return newError(domain.ErrorKindInvalidRecord, opReleaseLease, "a started run releases its lease by writing its terminal record", nil)
	}
	rec.Lease = nil
	rec.UpdatedAt = now
	if err := domain.ValidateRunRecord(rec); err != nil {
		return newError(kindOfRunError(err), opReleaseLease, "invalid run record", err)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opReleaseLease, "failed to encode run record", err)
	}
	if int64(len(payload)) > s.maxRecordBytes {
		return newError(domain.ErrorKindCaptureLimit, opReleaseLease, "encoded run record exceeds the size bound", nil)
	}
	return s.writeRecordLocked(id, payload)
}

// sameLeaseBasis reports whether the durable lease is still the exact one a
// decision was based on: same presence, same generation, same holder, and the
// same expiry state at now. Any difference means another writer moved the
// lease since the read, so the decision must not be written.
func sameLeaseBasis(basis, durable *domain.Lease, now time.Time) bool {
	if basis == nil || durable == nil {
		return basis == nil && durable == nil
	}
	return basis.Generation == durable.Generation &&
		basis.Holder == durable.Holder &&
		basis.Expired(now) == durable.Expired(now)
}

// appendLeaseEventLocked appends one lease audit event with the next
// contiguous sequence and the store clock's timestamp. The presented lease is
// the one just installed or renewed, so the audit append is fenced exactly
// like any other write. op is the caller's operation, so a failure on this
// path is labelled with the operation the caller actually invoked (acquire
// versus heartbeat) rather than a fixed lease-family name.
func (s *Store) appendLeaseEventLocked(id string, lease *domain.Lease, typ domain.RunEventType, detail, op string) error {
	state, err := s.ledgerState(runDir(id), op)
	if err != nil {
		return err
	}
	return s.appendLocked(id, lease, domain.RunEvent{
		Seq:      state.LastSeq + 1,
		TS:       s.now().UTC(),
		Type:     typ,
		Detail:   detail,
		Redacted: true,
	}, op)
}
