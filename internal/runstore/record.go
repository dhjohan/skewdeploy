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

// writeRecordLocked performs the atomic record write while the per-run lock
// is held by the caller.
func (s *Store) writeRecordLocked(id string, payload []byte) error {
	dir, err := s.ensureRunDir(id, opWriteRecord)
	if err != nil {
		return err
	}
	return s.writeFileAtomic(dir, recordFileName, payload, opWriteRecord)
}

// ReadRecord reads and validates run.json while the per-run lock is held. A
// genuine absence is reported as RECORD_NOT_FOUND; empty, truncated,
// malformed, or trailing-content JSON is a classified error, and a zero-value
// record is never returned with a nil error.
func (s *Store) ReadRecord(ctx context.Context, runID string) (domain.RunRecord, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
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
