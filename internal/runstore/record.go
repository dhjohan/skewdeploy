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
func (s *Store) WriteRecord(ctx context.Context, runID string, rec domain.RunRecord) error {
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
	lock, err := s.withLock(ctx, id, opWriteRecord, true)
	if err != nil {
		return err
	}
	werr := s.writeRecordLocked(id, payload)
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

	lock, err := s.withLock(ctx, id, opCreateRun, true)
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
	exists, err := s.recordExists(dir)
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
func (s *Store) recordExists(dir string) (bool, error) {
	info, err := s.inspectStateFile(dir, recordFileName, opCreateRun)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Size() == 0 {
		return false, newError(domain.ErrorKindInvalidRecord, opCreateRun, "run record is empty", nil)
	}
	return true, nil
}

// requireRunRecord asserts that a run has a durable record before any other
// durable state may be written for it. The check is a bounded stat, not a
// decode: the heartbeat path must not pay a full record parse per append.
func (s *Store) requireRunRecord(dir string) error {
	exists, err := s.recordExists(dir)
	if err != nil {
		return err
	}
	if !exists {
		return newError(domain.ErrorKindRecordNotFound, opAppendEvent, "run record not found", nil)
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
func (s *Store) requireRunDirAndRecord(id string) (string, error) {
	dir, err := s.requireRunDir(id, opAppendEvent)
	if err != nil {
		return "", err
	}
	if err := s.requireRunRecord(dir); err != nil {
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
	lock, err := s.withLock(ctx, id, opReadRecord, false)
	if err != nil {
		return domain.RunRecord{}, err
	}
	rec, rerr := s.readRecordLocked(id)
	uerr := lock.Unlock()
	if rerr != nil {
		return domain.RunRecord{}, rerr
	}
	return rec, uerr
}

// readRecordLocked performs the record read while the per-run lock is held.
func (s *Store) readRecordLocked(id string) (domain.RunRecord, error) {
	dir, err := s.requireRunDir(id, opReadRecord)
	if err != nil {
		return domain.RunRecord{}, err
	}
	data, err := s.readFileBounded(dir, recordFileName, s.maxRecordBytes, opReadRecord)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return domain.RunRecord{}, newError(domain.ErrorKindRecordNotFound, opReadRecord, "run record not found", err)
		}
		return domain.RunRecord{}, err
	}
	var rec domain.RunRecord
	if err := decodeJSONValue(data, &rec); err != nil {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, opReadRecord, "run record is corrupt", err)
	}
	// A durable document that fails validation is corrupt state, not a
	// caller-supplied mistake, so a read always classifies it as
	// INVALID_RECORD even when the underlying domain kind is INVALID_RUN_ID.
	// A write keeps the domain kind because there the record is caller input.
	if err := domain.ValidateRunRecord(rec); err != nil {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, opReadRecord, "run record failed validation", err)
	}
	if rec.RunID != id {
		return domain.RunRecord{}, newError(domain.ErrorKindInvalidRecord, opReadRecord, "run record id does not match the run directory", nil)
	}
	return rec, nil
}
