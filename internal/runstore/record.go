package runstore

import (
	"context"
	"errors"
	"io/fs"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// WriteRecord atomically persists rec as run.json in the run directory. The
// whole write happens while the per-run lock is held. The record must
// validate, its run id must match runID, and the encoded payload must fit
// the record size bound.
//
// The write is fenced: lease must be the lease currently stored in the run's
// record, same holder and same generation, unexpired. An unleased run accepts
// only a nil lease. A record write may refresh the lease it already holds or
// clear it; installing, reclaiming, or transferring one is AcquireLease's
// job, so a crafted record cannot mint a new generation behind the fence.
func (s *Store) WriteRecord(ctx context.Context, runID string, lease *domain.Lease, rec domain.RunRecord) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opWriteRecord); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opWriteRecord, runID)
	if err != nil {
		return err
	}
	if err := domain.ValidateRunRecord(rec); err != nil {
		return newError(kindOfRunError(err), opWriteRecord, "invalid run record", err)
	}
	if rec.RunID != id {
		return newError(domain.ErrorKindInvalidRunID, opWriteRecord, "record run id does not match the requested run id", nil)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opWriteRecord, "failed to encode run record", err)
	}
	if int64(len(payload)) > s.maxRecordBytes {
		return newError(domain.ErrorKindCaptureLimit, opWriteRecord, "encoded run record exceeds the size bound", nil)
	}
	lock, err := s.withLock(ctx, id, opWriteRecord, true, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	werr := s.writeRecordGuardedLocked(id, lease, rec, payload, opWriteRecord)
	uerr := lock.Unlock()
	if werr != nil {
		return werr
	}
	return uerr
}

// CreateRun writes the initial record for a run that does not exist yet. It
// is the only entry point that may create durable run state, and it fails
// with RUN_EXISTS when the run already has a record, so a duplicated create
// can never overwrite a live run.
//
// Everything else in this package treats the record as the precondition for
// durable state: appending an event to a run with no record is
// RECORD_NOT_FOUND rather than a silently created run directory.
func (s *Store) CreateRun(ctx context.Context, rec domain.RunRecord) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opCreateRun); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opCreateRun, rec.RunID)
	if err != nil {
		return err
	}
	if err := domain.ValidateRunRecord(rec); err != nil {
		return newError(kindOfRunError(err), opCreateRun, "invalid run record", err)
	}
	if rec.Status != domain.RunStatusCreated {
		return newError(domain.ErrorKindInvalidRecord, opCreateRun, "a new run must start in CREATED", nil)
	}
	if rec.Lease != nil {
		// AcquireLease is the only operation that installs a lease, and it
		// mints the first generation itself. Accepting a lease here would let
		// a crafted record bypass that generation discipline.
		return newError(domain.ErrorKindInvalidRecord, opCreateRun, "a new run must not carry a lease; acquire it with AcquireLease", nil)
	}

	lock, err := s.withLock(ctx, id, opCreateRun, true, "", false)
	if err != nil {
		return err
	}
	cerr := s.createRunLocked(id, rec)
	uerr := lock.Unlock()
	if cerr != nil {
		return cerr
	}
	return uerr
}

// createRunLocked writes the initial record while the per-run lock is held,
// rejecting a run that already has one.
func (s *Store) createRunLocked(id string, rec domain.RunRecord) error {
	dir, err := s.ensureRunDir(id, opCreateRun)
	if err != nil {
		return err
	}
	exists, err := s.recordExists(dir, opCreateRun)
	if err != nil {
		return err
	}
	if exists {
		return newError(domain.ErrorKindRunExists, opCreateRun, "run already exists", nil)
	}
	payload, err := encodeJSONLine(rec)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opCreateRun, "failed to encode run record", err)
	}
	if int64(len(payload)) > s.maxRecordBytes {
		return newError(domain.ErrorKindCaptureLimit, opCreateRun, "encoded run record exceeds the size bound", nil)
	}
	return s.writeFileAtomic(dir, recordFileName, payload, opCreateRun)
}

// recordExists reports whether dir/run.json is present, and applies the same
// trust checks as a read: a symlink or a non-regular file is a classified
// error rather than a missing record, so an attacker cannot make a run look
// non-existent by planting an unusable file. A zero-length file is present
// but unusable, which is corruption rather than absence.
func (s *Store) recordExists(dir, op string) (bool, error) {
	info, err := s.inspectStateFile(dir, recordFileName, op)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Size() == 0 {
		return false, newError(domain.ErrorKindInvalidRecord, op, "run record is empty", nil)
	}
	return true, nil
}

// requireRunRecord asserts that a run has a durable record before any other
// durable state may be written for it. The check is a bounded stat, not a
// decode: the heartbeat path must not pay a full record parse per append.
func (s *Store) requireRunRecord(dir, op string) error {
	exists, err := s.recordExists(dir, op)
	if err != nil {
		return err
	}
	if !exists {
		return newError(domain.ErrorKindRecordNotFound, op, "run record not found", nil)
	}
	return nil
}

// writeRecordLocked performs the atomic record write while the per-run lock
// is held by the caller.
func (s *Store) writeRecordLocked(id string, payload []byte) error {
	dir, err := s.ensureRunDir(id, opWriteRecord)
	if err != nil {
		return err
	}
	return s.writeFileAtomic(dir, recordFileName, payload, opWriteRecord)
}

// requireRunDirAndRecord resolves an existing run directory and asserts that
// it holds a usable record. It never creates anything.
func (s *Store) requireRunDirAndRecord(id, op string) (string, error) {
	dir, err := s.requireRunDir(id, op)
	if err != nil {
		return "", err
	}
	if err := s.requireRunRecord(dir, op); err != nil {
		return "", err
	}
	return dir, nil
}

// ReadRecord reads and validates run.json while the per-run lock is held. A
// genuine absence is reported as RECORD_NOT_FOUND; empty, truncated,
// malformed, or trailing-content JSON is a classified error, and a zero-value
// record is never returned with a nil error.
func (s *Store) ReadRecord(ctx context.Context, runID string) (domain.RunRecord, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opReadRecord); err != nil {
		return domain.RunRecord{}, err
	}
	defer s.release()
	id, err := validateRunID(opReadRecord, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	lock, err := s.readLock(ctx, id, opReadRecord)
	if err != nil {
		return domain.RunRecord{}, err
	}
	rec, rerr := s.readRecordLocked(id, opReadRecord)
	var uerr error
	if lock != nil {
		uerr = lock.Unlock()
	}
	if rerr != nil {
		return domain.RunRecord{}, rerr
	}
	return rec, uerr
}

// readRecordLocked performs the record read while the per-run lock is held.
// op is the public operation the caller is performing, so an error is always
// labelled with the operation the caller actually invoked rather than with
// this shared helper's name.
func (s *Store) readRecordLocked(id, op string) (domain.RunRecord, error) {
	dir, err := s.requireRunDir(id, op)
	if err != nil {
		return domain.RunRecord{}, err
	}
	data, err := s.readFileBounded(dir, recordFileName, s.maxRecordBytes, op)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return domain.RunRecord{}, newError(domain.ErrorKindRecordNotFound, op, "run record not found", err)
		}
		return domain.RunRecord{}, err
	}
	var rec domain.RunRecord
	if err := decodeJSONValue(data, &rec); err != nil {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, op, "run record is corrupt", err)
	}
	// A durable document that fails validation is corrupt state, not a
	// caller-supplied mistake, so a read always classifies it as
	// INVALID_RECORD even when the underlying domain kind is INVALID_RUN_ID.
	// A write keeps the domain kind because there the record is caller input.
	if err := domain.ValidateRunRecord(rec); err != nil {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, op, "run record failed validation", err)
	}
	if rec.RunID != id {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, op, "run record id does not match the run directory", nil)
	}
	return rec, nil
}
