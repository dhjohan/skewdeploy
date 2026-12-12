package runstore

import (
	"context"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// Mutate runs fn while holding the per-run lock for runID, and is the only
// way to compose more than one durable write atomically.
//
// The run directory is created if absent, because this is the path that
// creates a run: `WriteRecord` inside fn brings it into existence. Nothing
// else may append to a run without a record, so `RunTx.AppendEvent` refuses a
// run whose record does not exist yet, and a transaction that appends before
// it writes its record fails with RECORD_NOT_FOUND.
//
// The public Read/Write/Append methods each acquire and release the lock
// themselves, so two calls cannot span a critical section: another process
// can interleave between them, and a reader can observe a status change
// with no matching event, or an event for a status that was never written.
// Calling those methods from fn is also a deadlock, because the in-process
// half of the lock is a single token that Mutate already holds.
//
// fn must therefore use only the RunTx methods, and must be short. Closing
// run resources inside fn is forbidden: a cleanup failure would then block
// the state machine instead of reaching a terminal outcome. Durable state
// changes belong here; resource cleanup belongs to the shutdown path
// outside the lock.
//
// If fn returns an error, no terminal state of its own is written by the
// store: the failure is surfaced and the caller decides what to persist.
//
// Mutate guarantees an atomic critical section, not a rollback. Every
// individual write is atomic, and no other process can observe or interleave
// a partial group, but a write that already completed stays durable when a
// later step fails, because each durable write is a completed rename. A
// caller that needs "both or neither" must read the current record first and
// write it back if a later step fails; the store cannot undo a completed
// write without introducing the very window atomic replacement exists to
// prevent.
// The transaction carries lease as its identity for the whole critical
// section: RunTx.WriteRecord and RunTx.AppendEvent are fenced with it, and fn
// cannot present a different one per call.
func (s *Store) Mutate(ctx context.Context, runID string, lease *domain.Lease, fn func(*RunTx) error) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opMutate); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opMutate, runID)
	if err != nil {
		return err
	}
	lock, err := s.withLock(ctx, id, opMutate, true)
	if err != nil {
		return err
	}
	tx := &RunTx{store: s, runID: id, dir: runDir(id), lease: lease}
	merr := fn(tx)
	uerr := lock.Unlock()
	if merr != nil {
		return merr
	}
	return uerr
}

// RunTx is one store transaction. Every method operates on durable state
// while the per-run lock is already held, so each write is atomic and the
// group of writes is atomic as a whole.
type RunTx struct {
	store   *Store
	runID   string
	dir     string
	lease   *domain.Lease
	ledger  LedgerState
	haveLed bool
}

// RunID returns the run identifier this transaction is scoped to.
func (tx *RunTx) RunID() string { return tx.runID }

// ReadRecord reads and validates the run record. It is the locked half of
// Store.ReadRecord; use it instead of Store.ReadRecord inside fn.
func (tx *RunTx) ReadRecord() (domain.RunRecord, error) {
	return tx.store.readRecordLocked(tx.runID, opReadRecord)
}

// WriteRecord atomically replaces the run record. It is the locked half of
// Store.WriteRecord.
func (tx *RunTx) WriteRecord(rec domain.RunRecord) error {
	if err := domain.ValidateRunRecord(rec); err != nil {
		return newError(kindOfRunError(err), opWriteRecord, "invalid run record", err)
	}
	if rec.RunID != tx.runID {
		return newError(domain.ErrorKindInvalidRunID, opWriteRecord, "record run id does not match the transaction run id", nil)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opWriteRecord, "failed to encode run record", err)
	}
	if int64(len(payload)) > tx.store.maxRecordBytes {
		return newError(domain.ErrorKindCaptureLimit, opWriteRecord, "encoded run record exceeds the size bound", nil)
	}
	return tx.store.writeRecordGuardedLocked(tx.runID, tx.lease, rec, payload, opWriteRecord)
}

// AppendEvent appends one event to the ledger. It is the locked half of
// Store.AppendEvent: the sequence is validated against the transaction's own
// view of the ledger, so consecutive appends inside one Mutate stay
// contiguous without re-reading the durable file each time.
func (tx *RunTx) AppendEvent(e domain.RunEvent) error {
	if err := tx.store.requireRunRecord(tx.dir, opAppendEvent); err != nil {
		return err
	}
	durable, err := tx.store.durableLease(tx.runID, opAppendEvent)
	if err != nil {
		return err
	}
	if err := fencedWriteGuard(durable, tx.lease, tx.store.now(), opAppendEvent); err != nil {
		return err
	}
	state, err := tx.ledgerState()
	if err != nil {
		return err
	}
	if err := validateEventForAppend(e, state.LastSeq); err != nil {
		return err
	}
	line, err := encodeEventLine(e, tx.store.maxEventBytes)
	if err != nil {
		return err
	}
	// Rotation is keyed on the transaction's view, so appends inside one
	// Mutate rotate exactly when an unbatched append would have.
	if state.ActiveCount >= tx.store.maxEvents {
		if err := tx.store.rotateLocked(tx.dir, opAppendEvent); err != nil {
			return err
		}
		state.ActiveCount = 0
	}
	if err := tx.store.appendLineLocked(tx.dir, line, opAppendEvent); err != nil {
		return err
	}
	// LedgerState is a value type, so the updated view must be written back to
	// the transaction rather than left in this local copy.
	state.LastSeq = e.Seq
	state.ActiveCount++
	tx.ledger = state
	return nil
}

// LedgerState reports the transaction's cached view of the ledger, reading
// the durable files at most once per transaction.
func (tx *RunTx) LedgerState() (LedgerState, error) {
	return tx.ledgerState()
}

func (tx *RunTx) ledgerState() (LedgerState, error) {
	if !tx.haveLed {
		state, err := tx.store.ledgerState(tx.dir, opAppendEvent)
		if err != nil {
			return LedgerState{}, err
		}
		tx.ledger = state
		tx.haveLed = true
	}
	return tx.ledger, nil
}
