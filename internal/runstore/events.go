package runstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// AppendEvent appends one event to the run's ledger. The per-run lock is held
// for the whole append. The event must carry the next contiguous sequence
// number (1 when the log is empty), must be marked redacted, its detail must
// fit domain.MaxEventDetailLen, and its encoded line must fit the per-line
// size bound.
func (s *Store) AppendEvent(runID string, e domain.RunEvent) error {
	id, err := validateRunID(opAppendEvent, runID)
	if err != nil {
		return err
	}
	lock, err := s.withLock(context.Background(), id, opAppendEvent, true)
	if err != nil {
		return err
	}
	aerr := s.appendLocked(id, e)
	uerr := lock.Unlock()
	if aerr != nil {
		return aerr
	}
	return uerr
}

// appendLocked performs the append while the per-run lock is held by the
// caller.
func (s *Store) appendLocked(id string, e domain.RunEvent) error {
	dir, err := s.ensureRunDir(id, opAppendEvent)
	if err != nil {
		return err
	}
	lastSeq, activeCount, err := s.ledgerTail(dir)
	if err != nil {
		return err
	}
	if err := domain.ValidateRunEvent(e, lastSeq); err != nil {
		return newError(kindOfRunError(err), opAppendEvent, "invalid run event", err)
	}
	if !e.Redacted {
		return newError(domain.ErrorKindInvalidRecord, opAppendEvent, "event must be marked redacted", nil)
	}
	if len(e.Detail) > domain.MaxEventDetailLen {
		return newError(domain.ErrorKindInvalidRecord, opAppendEvent, "event detail exceeds the bound", nil)
	}
	line, err := encodeJSONLine(e)
	if err != nil {
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to encode event", err)
	}
	if len(line) > s.maxEventBytes {
		return newError(domain.ErrorKindCaptureLimit, opAppendEvent, "encoded event line exceeds the size bound", nil)
	}
	if activeCount >= s.maxEvents {
		if err := s.rotateLocked(dir); err != nil {
			return err
		}
	}
	active := path.Join(dir, eventsFileName)
	f, err := s.root.OpenFile(active, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to open event ledger", err)
	}
	n, werr := f.Write(line)
	if werr == nil && n != len(line) {
		werr = io.ErrShortWrite
	}
	if werr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to append event", werr)
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to sync event ledger", serr)
	}
	if cerr := f.Close(); cerr != nil {
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to close event ledger", cerr)
	}
	if s.afterAppend != nil {
		if herr := s.afterAppend(); herr != nil {
			return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "injected post-append failure", herr)
		}
	}
	return nil
}

// rotateLocked atomically renames the active ledger onto the previous-ledger
// name, replacing any older previous file, so at most two ledger files are
// retained. Sequence numbers continue across rotation. If rotation fails the
// append fails and the old logs stay valid and sequence-intact.
func (s *Store) rotateLocked(dir string) error {
	if s.beforeRotate != nil {
		if herr := s.beforeRotate(); herr != nil {
			return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "injected pre-rotation failure", herr)
		}
	}
	active := path.Join(dir, eventsFileName)
	previous := path.Join(dir, eventsPreviousFileName)
	if err := s.root.Rename(active, previous); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "active ledger missing during rotation", err)
		}
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to rotate event ledger", err)
	}
	if err := syncDir(s.root, dir); err != nil {
		return newError(domain.ErrorKindMalformedOutput, opAppendEvent, "failed to sync directory after rotation", err)
	}
	return nil
}

// ledgerTail returns the last retained sequence number and the number of
// events in the active ledger file. A missing or empty active file means zero
// active events; the previous file still provides the last sequence number.
// A corrupt ledger is an error, never a silent reset.
func (s *Store) ledgerTail(dir string) (uint64, int, error) {
	maxFile := s.ledgerFileMaxBytes()
	active, err := s.readOptionalFile(dir, eventsFileName, maxFile, opAppendEvent)
	if err != nil {
		return 0, 0, err
	}
	if active != nil {
		events, err := decodeLedger(active, s.maxEvents, s.maxEventBytes, opAppendEvent)
		if err != nil {
			return 0, 0, err
		}
		if len(events) > 0 {
			if err := validateLedgerChunk(events, opAppendEvent); err != nil {
				return 0, 0, err
			}
			// A rotated-out ledger that does not end exactly one sequence
			// below the active ledger's first entry means the log was rolled
			// back or tampered with, so the append must not continue quietly.
			previous, err := s.readOptionalFile(dir, eventsPreviousFileName, maxFile, opAppendEvent)
			if err != nil {
				return 0, 0, err
			}
			if previous != nil {
				priorEvents, err := decodeLedger(previous, s.maxEvents, s.maxEventBytes, opAppendEvent)
				if err != nil {
					return 0, 0, err
				}
				if len(priorEvents) > 0 {
					if err := validateLedgerChunk(priorEvents, opAppendEvent); err != nil {
						return 0, 0, err
					}
					if want := events[0].Seq - 1; priorEvents[len(priorEvents)-1].Seq != want {
						return 0, 0, newError(domain.ErrorKindInvalidRecord, opAppendEvent, "rotated event ledger does not continue the active ledger", nil)
					}
				}
			}
			return events[len(events)-1].Seq, len(events), nil
		}
	}
	previous, err := s.readOptionalFile(dir, eventsPreviousFileName, maxFile, opAppendEvent)
	if err != nil {
		return 0, 0, err
	}
	if previous == nil {
		return 0, 0, nil
	}
	events, err := decodeLedger(previous, s.maxEvents, s.maxEventBytes, opAppendEvent)
	if err != nil {
		return 0, 0, err
	}
	if len(events) == 0 {
		return 0, 0, nil
	}
	if err := validateLedgerChunk(events, opAppendEvent); err != nil {
		return 0, 0, err
	}
	return events[len(events)-1].Seq, 0, nil
}

// ReadEvents returns the retained events in sequence order while the per-run
// lock is held. The previous ledger is parsed before the active one, both
// file count and total size are bounded, a trailing newline is accepted, and
// any malformed interior line, non-contiguous sequence, or invalid event is
// a classified error — a corrupt final line is never silently dropped and
// partial success is never returned.
func (s *Store) ReadEvents(runID string) ([]domain.RunEvent, error) {
	id, err := validateRunID(opReadEvents, runID)
	if err != nil {
		return nil, err
	}
	lock, err := s.withLock(context.Background(), id, opReadEvents, false)
	if err != nil {
		return nil, err
	}
	events, rerr := s.readEventsLocked(id)
	uerr := lock.Unlock()
	if rerr != nil {
		return nil, rerr
	}
	return events, uerr
}

// readEventsLocked performs the ledger read while the per-run lock is held.
func (s *Store) readEventsLocked(id string) ([]domain.RunEvent, error) {
	dir, err := s.requireRunDir(id, opReadEvents)
	if err != nil {
		return nil, err
	}
	maxFile := s.ledgerFileMaxBytes()
	maxTotal := 2*maxFile + int64(s.maxEventBytes)
	events := make([]domain.RunEvent, 0, 2*s.maxEvents)
	var total int64
	for _, name := range []string{eventsPreviousFileName, eventsFileName} {
		data, err := s.readOptionalFile(dir, name, maxFile, opReadEvents)
		if err != nil {
			return nil, err
		}
		if data == nil {
			continue
		}
		total += int64(len(data))
		if total > maxTotal {
			return nil, newError(domain.ErrorKindCaptureLimit, opReadEvents, "event ledger exceeds the total size bound", nil)
		}
		parsed, err := decodeLedger(data, s.maxEvents, s.maxEventBytes, opReadEvents)
		if err != nil {
			return nil, err
		}
		for _, e := range parsed {
			if len(events) >= 2*s.maxEvents {
				return nil, newError(domain.ErrorKindCaptureLimit, opReadEvents, "event ledger exceeds the event bound", nil)
			}
			prev := uint64(0)
			if len(events) > 0 {
				prev = events[len(events)-1].Seq
			}
			if err := validateEvent(e, prev, len(events) == 0, opReadEvents); err != nil {
				return nil, err
			}
			events = append(events, e)
		}
	}
	return events, nil
}

// ledgerFileMaxBytes bounds one ledger file: at most maxEvents lines of at
// most maxEventBytes each.
func (s *Store) ledgerFileMaxBytes() int64 {
	return int64(s.maxEvents) * int64(s.maxEventBytes)
}

// decodeLedger structurally decodes one JSONL ledger chunk: every line must
// be a single JSON object with no unknown fields, no line may exceed the
// per-line bound, at most maxLines lines are accepted, the file must end with
// exactly one trailing newline, and empty interior lines are rejected.
//
// Three further encodings are rejected as corruption instead of absorbed: a
// carriage return anywhere in a line, any whitespace after the closing brace,
// and a present zero-length chunk. The store always writes `}\n`, and after a
// rotation the active file is absent rather than empty, so each of those
// shapes proves a foreign writer, a text-mode transfer, or a tampering
// attempt rather than a legitimate store artefact.
func decodeLedger(data []byte, maxLines, maxLineBytes int, op string) ([]domain.RunEvent, error) {
	if len(data) == 0 {
		return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger is empty", nil)
	}
	if !bytes.HasSuffix(data, []byte{'\n'}) {
		return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger is truncated", nil)
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	if len(lines) > maxLines {
		return nil, newError(domain.ErrorKindCaptureLimit, op, "event ledger exceeds the line bound", nil)
	}
	events := make([]domain.RunEvent, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger contains an empty line", nil)
		}
		if len(line) > maxLineBytes {
			return nil, newError(domain.ErrorKindCaptureLimit, op, "event ledger line exceeds the size bound", nil)
		}
		if bytes.IndexByte(line, '\r') >= 0 {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line contains a carriage return", nil)
		}
		if line[len(line)-1] != '}' {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has trailing content", nil)
		}
		if !topLevelIsObject(line) {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line is not a JSON object", nil)
		}
		if err := checkNoDuplicateKeys(line); err != nil {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has duplicate or malformed JSON keys", err)
		}
		var e domain.RunEvent
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line is malformed", err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has trailing content", nil)
		}
		events = append(events, e)
	}
	return events, nil
}

// validateLedgerChunk validates one decoded ledger chunk, requiring positive,
// contiguous sequence numbers. The first retained sequence may be greater
// than 1 because rotation can drop older lines.
func validateLedgerChunk(events []domain.RunEvent, op string) error {
	for i, e := range events {
		prev := uint64(0)
		if i > 0 {
			prev = events[i-1].Seq
		}
		if err := validateEvent(e, prev, i == 0, op); err != nil {
			return err
		}
	}
	return nil
}

// validateEvent validates one retained event. When first is true the previous
// sequence is unknown (rotation may have dropped older lines), so contiguity
// against history is not asserted and everything else is validated against
// seq-1; otherwise the sequence must be exactly prev+1.
func validateEvent(e domain.RunEvent, prev uint64, first bool, op string) error {
	if first {
		if e.Seq == 0 {
			return newError(domain.ErrorKindInvalidRecord, op, "event sequence must be positive", nil)
		}
		prev = e.Seq - 1
	}
	if err := domain.ValidateRunEvent(e, prev); err != nil {
		return newError(kindOfRunError(err), op, "event ledger sequence is not contiguous or invalid", err)
	}
	return nil
}
