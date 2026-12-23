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
	"unicode/utf8"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// AppendEvent appends one event to the run's ledger. The per-run lock is held
// for the whole append. The event must carry the next contiguous sequence
// number (1 when the log is empty), must be marked redacted, its detail must
// fit domain.MaxEventDetailLen, and its encoded line must fit the per-line
// size bound.
//
// The append is fenced against the durable lease, so a writer whose lease was
// reclaimed gets STALE_LEASE instead of appending into a run it no longer
// owns. Fencing reads the record, which supersedes the earlier stat-only
// record check: ownership cannot be verified without the stored lease.
//
// A terminal run rejects the append with TERMINAL_IMMUTABLE, even when both
// the durable and presented leases are nil: a terminal record is immutable,
// and its missing lease must not read as an unleased writer.
func (s *Store) AppendEvent(ctx context.Context, runID string, lease *domain.Lease, e domain.RunEvent) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opAppendEvent); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opAppendEvent, runID)
	if err != nil {
		return err
	}
	// create=false: appending must never bring a run into existence, because an
	//// event is a fact about a run that already has a record.
	lock, err := s.withLock(ctx, id, opAppendEvent, false, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	aerr := s.appendLocked(id, lease, e, opAppendEvent)
	uerr := lock.Unlock()
	if aerr != nil {
		return aerr
	}
	return uerr
}

// appendLocked performs the append while the per-run lock is held by the
// caller. The run's record must already exist: an event is a fact about a run,
// so appending one for a run that was never created is RECORD_NOT_FOUND
// rather than a silently created run directory. The record also carries the
// durable lease the append is fenced against.
//
// op is the operation the caller invoked, and every failure on this path is
// labelled with it. The caller's operation, not this shared helper's name, is
// what the error surface must show: a caller that composes an append inside a
// larger write (AddResource, RemoveResource, AcquireLease) must not have its
// failure relabelled as append-event. This is the same contract
// readRecordLocked(id, op) follows.
func (s *Store) appendLocked(id string, lease *domain.Lease, e domain.RunEvent, op string) error {
	if err := s.assertEventAppendable(id, lease, op); err != nil {
		return err
	}
	dir := runDir(id)
	state, err := s.ledgerState(dir, op)
	if err != nil {
		return err
	}
	if err := validateEventForAppend(e, state.LastSeq); err != nil {
		return err
	}
	line, err := encodeEventLine(e, s.maxEventBytes)
	if err != nil {
		return err
	}
	if state.ActiveCount >= s.maxEvents {
		if err := s.rotateLocked(dir, op); err != nil {
			return err
		}
	}
	return s.appendLineLocked(dir, line, op)
}

// assertEventAppendable checks the two append-time fences in one place: a
// terminal run is closed forever, even when both the durable and presented
// leases are nil, and a live run still requires the exact fenced lease. The
// terminal check deliberately precedes the lease guard because terminal
// records carry no lease, so nil-on-nil would otherwise look like a valid
// unleased writer.
func (s *Store) assertEventAppendable(id string, lease *domain.Lease, op string) error {
	rec, err := s.readRecordLocked(id, op)
	if err != nil {
		return err
	}
	if rec.Status.IsTerminal() {
		return newError(domain.ErrorKindTerminalImmutable, op, "a terminal run cannot accept events", nil)
	}
	return fencedWriteGuard(rec.Lease, lease, s.now(), op)
}

// validateEventForAppend classifies one event against the ledger's current
// last sequence number.
func validateEventForAppend(e domain.RunEvent, lastSeq uint64) error {
	if err := domain.ValidateRunEvent(e, lastSeq); err != nil {
		return newError(kindOfRunError(err), opAppendEvent, "invalid run event", err)
	}
	if !e.Redacted {
		return newError(domain.ErrorKindInvalidRecord, opAppendEvent, "event must be marked redacted", nil)
	}
	if utf8.RuneCountInString(e.Detail) > domain.MaxEventDetailLen {
		return newError(domain.ErrorKindInvalidRecord, opAppendEvent, "event detail exceeds the bound", nil)
	}
	return nil
}

// encodeEventLine encodes one event as exactly one ledger line and bounds
// its encoded size.
func encodeEventLine(e domain.RunEvent, maxEventBytes int) ([]byte, error) {
	line, err := encodeJSONLine(e)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opAppendEvent, "failed to encode event", err)
	}
	if len(line) > maxEventBytes {
		return nil, newError(domain.ErrorKindCaptureLimit, opAppendEvent, "encoded event line exceeds the size bound", nil)
	}
	return line, nil
}

// appendLineLocked writes one already-validated ledger line to the active
// file and reports success only after the write is verified, synced, and
// closed. A newly created active file also gets a directory sync so its name
// is durable; appending to an existing file does not repeat that entry sync.
// Rotation is the caller's decision so that a batched transaction
// and an unbatched append rotate at exactly the same boundary.
//
// op is the operation the caller invoked. The line write is the last step of
// every append path — including one composed inside a resource or lease
// write — so its failures carry the caller's operation, exactly as the
// guards above it do.
func (s *Store) appendLineLocked(dir string, line []byte, op string) error {
	active := path.Join(dir, eventsFileName)
	created := false
	f, err := s.root.OpenFile(active, os.O_APPEND|os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		created = true
	} else if errors.Is(err, fs.ErrExist) {
		f, err = s.root.OpenFile(active, os.O_APPEND|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to open event ledger", err)
	}
	n, werr := f.Write(line)
	if werr == nil && n != len(line) {
		werr = io.ErrShortWrite
	}
	if werr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to append event", werr)
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to sync event ledger", serr)
	}
	if cerr := f.Close(); cerr != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to close event ledger", cerr)
	}
	if created {
		if derr := s.syncDir(s.root, dir); derr != nil {
			return newError(domain.ErrorKindStoreIOFailed, op, "failed to sync directory after event ledger creation", derr)
		}
	}
	if s.afterAppend != nil {
		if herr := s.afterAppend(); herr != nil {
			return newError(domain.ErrorKindStoreIOFailed, op, "injected post-append failure", herr)
		}
	}
	return nil
}

// rotateLocked atomically renames the active ledger onto the previous-ledger
// name, replacing any older previous file, so at most two ledger files are
// retained. Sequence numbers continue across rotation. If rotation fails the
// append fails and the old logs stay valid and sequence-intact.
//
// op is the operation the caller invoked, so a rotation failure inside a
// composed write (a resource or lease write that also appends its audit
// event) is labelled with the caller's operation rather than append-event.
func (s *Store) rotateLocked(dir string, op string) error {
	if s.beforeRotate != nil {
		if herr := s.beforeRotate(); herr != nil {
			return newError(domain.ErrorKindStoreIOFailed, op, "injected pre-rotation failure", herr)
		}
	}
	active := path.Join(dir, eventsFileName)
	previous := path.Join(dir, eventsPreviousFileName)
	if err := s.root.Rename(active, previous); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return newError(domain.ErrorKindStoreIOFailed, op, "active ledger missing during rotation", err)
		}
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to rotate event ledger", err)
	}
	if err := s.syncDir(s.root, dir); err != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to sync directory after rotation", err)
	}
	return nil
}

// LedgerState is the bounded view of one run's ledger that the append path
// and the rotation trigger need. Every field is derived from bounded head or
// tail reads, so appending is O(1) in the size of the ledger rather than
// O(n) in the number of retained events.
type LedgerState struct {
	// LastSeq is the last retained sequence number, across the active file
	// and, when there is no active file, across the previous one.
	LastSeq uint64
	// ActiveFirstSeq is the first sequence number in the active file, or 0
	// when there is no active ledger.
	ActiveFirstSeq uint64
	// ActiveCount is the number of events in the active file. Zero when
	// there is no active ledger, which is the state after a rotation and
	// before the next append.
	ActiveCount int
	// PreviousLastSeq is the last sequence number in the rotated-out file,
	// or 0 when there is no previous ledger.
	PreviousLastSeq uint64
}

// ledgerState derives the ledger view from bounded reads. Both files are
// read only at their head and tail, and the two are validated against each
// other: a rotated-out ledger that does not end exactly one sequence below
// the active ledger's first entry means the log was rolled back or tampered
// with, so the append must not continue quietly.
//
// The append path therefore validates the first and last line of each file
// and not their interior. That is a deliberate scope: ReadEvents still
// parses and strictly validates every retained line, so a corrupt middle
// line is rejected on every read, while a batch of appends no longer pays
// O(n) to validate unaffected history each time.
func (s *Store) ledgerState(dir string, op string) (LedgerState, error) {
	var state LedgerState

	activeFirst, hasActive, err := s.ledgerFirstSeq(dir, eventsFileName, op)
	if err != nil {
		return LedgerState{}, err
	}
	activeLast, hasActiveTail, err := s.ledgerLastSeq(dir, eventsFileName, op)
	if err != nil {
		return LedgerState{}, err
	}
	if hasActive != hasActiveTail {
		// One bound says the file carries events and the other says it does
		// not, so its shape is not what this store could have written.
		return LedgerState{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger is inconsistent", nil)
	}

	previousLast, hasPrevious, err := s.ledgerLastSeq(dir, eventsPreviousFileName, op)
	if err != nil {
		return LedgerState{}, err
	}

	switch {
	case hasActive:
		state.LastSeq = activeLast
		state.ActiveFirstSeq = activeFirst
		if state.LastSeq < activeFirst {
			return LedgerState{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger is not monotonic", nil)
		}
		// The active file can hold at most maxEvents lines, so a wider span
		// of sequences is not a shape this store wrote. Bounding the span
		// here also keeps the conversion to int provably in range.
		span := state.LastSeq - activeFirst + 1 //nolint:gosec // G115: maxEvents is always positive because orDefault substitutes a positive default, so both directions of this comparison are in range.
		if span > uint64(s.maxEvents) {         //nolint:gosec // G115: maxEvents is positive by construction.
			return LedgerState{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger exceeds the event bound", nil)
		}
		state.ActiveCount = int(span) //nolint:gosec // G115: span is bounded above by maxEvents on the line above, so the conversion cannot overflow.
		if hasPrevious && previousLast != activeFirst-1 {
			return LedgerState{}, newError(domain.ErrorKindInvalidRecord, op, "rotated event ledger does not continue the active ledger", nil)
		}
		state.PreviousLastSeq = previousLast
	case hasPrevious:
		// No active ledger: either nothing has been appended yet, or the
		// process stopped between a rotation and the next append. Either way
		// the previous file owns the last sequence, and the next append
		// starts a fresh active file.
		state.LastSeq = previousLast
		state.PreviousLastSeq = previousLast
	}

	return state, nil
}

// ledgerFirstSeq reads the first line of one ledger file with a bounded
// prefix read. has is false only when the file is absent, which is a valid
// state after rotation.
func (s *Store) ledgerFirstSeq(dir, name string, op string) (uint64, bool, error) {
	window := int64(s.maxEventBytes) + 2
	data, err := s.readOptionalFilePrefix(dir, name, window, op)
	if err != nil {
		return 0, false, err
	}
	if data == nil {
		return 0, false, nil
	}
	line, ok := firstLedgerLine(data)
	if !ok {
		if len(data) == 0 {
			return 0, false, newError(domain.ErrorKindInvalidRecord, op, "event ledger is empty", nil)
		}
		if int64(len(data)) < window {
			// The whole file fit inside the window and carries no newline,
			// so the first line is incomplete — a torn head from a crash
			// between the write and its newline. That is truncation, exactly
			// as the tail reader and the repair path classify it, not an
			// oversized line.
			return 0, false, newError(domain.ErrorKindInvalidRecord, op, "event ledger head is truncated", nil)
		}
		// The file is at least a full window wide and the window is one byte
		// wider than a legal line, so a first line with no newline inside it
		// is a line that exceeds the bound.
		return 0, false, newError(domain.ErrorKindCaptureLimit, op, "first event ledger line exceeds the size bound", nil)
	}
	e, err := parseLedgerLine(line, s.maxEventBytes, op)
	if err != nil {
		return 0, false, err
	}
	if err := validateLedgerEntry(e, op); err != nil {
		return 0, false, err
	}
	return e.Seq, true, nil
}

// ledgerLastSeq reads the last line of one ledger file with a bounded
// suffix read. has is false only when the file is absent.
func (s *Store) ledgerLastSeq(dir, name string, op string) (uint64, bool, error) {
	window := int64(s.maxEventBytes) + 2
	data, err := s.readOptionalFileSuffix(dir, name, window, op)
	if err != nil {
		return 0, false, err
	}
	if data == nil {
		return 0, false, nil
	}
	line, ok := lastLedgerLine(data)
	if !ok {
		if len(data) == 0 {
			return 0, false, newError(domain.ErrorKindInvalidRecord, op, "event ledger is empty", nil)
		}
		return 0, false, newError(domain.ErrorKindInvalidRecord, op, "event ledger is truncated", nil)
	}
	e, err := parseLedgerLine(line, s.maxEventBytes, op)
	if err != nil {
		return 0, false, err
	}
	if err := validateLedgerEntry(e, op); err != nil {
		return 0, false, err
	}
	return e.Seq, true, nil
}

// validateLedgerEntry applies the full domain contract to one ledger line.
// The structural checks in parseLedgerLine only prove a line is a single
// JSON object; a line can still carry a zero or invalid sequence, an
// unknown type, or an unredacted detail, and the append path must reject
// those on the lines it does read.
func validateLedgerEntry(e domain.RunEvent, op string) error {
	// Validating against e.Seq-1 accepts any positive sequence number, so
	// contiguity against history is not asserted here.
	if err := domain.ValidateRunEvent(e, e.Seq-1); err != nil {
		return newError(kindOfRunError(err), op, "event ledger entry is invalid", err)
	}
	return nil
}

// ReadEvents returns the retained events in sequence order while the per-run
// lock is held. The previous ledger is parsed before the active one, both
// file count and total size are bounded, a trailing newline is accepted, and
// any malformed interior line, non-contiguous sequence, or invalid event is
// a classified error — a corrupt final line is never silently dropped and
// partial success is never returned.
func (s *Store) ReadEvents(ctx context.Context, runID string) ([]domain.RunEvent, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opReadEvents); err != nil {
		return nil, err
	}
	defer s.release()
	id, err := validateRunID(opReadEvents, runID)
	if err != nil {
		return nil, err
	}
	lock, err := s.readLock(ctx, id, opReadEvents)
	if err != nil {
		return nil, err
	}
	events, rerr := s.readEventsLocked(id)
	var uerr error
	if lock != nil {
		uerr = lock.Unlock()
	}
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
	previous, err := s.readOptionalFile(dir, eventsPreviousFileName, maxFile, opReadEvents)
	if err != nil {
		return nil, err
	}
	active, err := s.readOptionalFile(dir, eventsFileName, maxFile, opReadEvents)
	if err != nil {
		return nil, err
	}
	return s.decodeRunLedgers(previous, active, opReadEvents)
}

// decodeRunLedgers parses and strictly validates one run's two retained
// ledger files, previous before active. A nil chunk means that file is
// absent, which is a valid state after a rotation; a present chunk must be
// non-empty, end with a newline, and hold only well-formed, contiguous,
// redacted events, with the two files continuing each other's sequence.
//
// This is the single definition of a healthy ledger. ReadEvents and ledger
// repair both run it, so a repair that reports success has by construction
// produced a state ReadEvents accepts; repair never re-implements the rules.
func (s *Store) decodeRunLedgers(previous, active []byte, op string) ([]domain.RunEvent, error) {
	maxFile := s.ledgerFileMaxBytes()
	maxTotal := 2*maxFile + int64(s.maxEventBytes)
	events := make([]domain.RunEvent, 0, 2*s.maxEvents)
	var total int64
	for _, data := range [][]byte{previous, active} {
		if data == nil {
			continue
		}
		total += int64(len(data))
		if total > maxTotal {
			return nil, newError(domain.ErrorKindCaptureLimit, op, "event ledger exceeds the total size bound", nil)
		}
		parsed, err := decodeLedger(data, s.maxEvents, s.maxEventBytes, op)
		if err != nil {
			return nil, err
		}
		for _, e := range parsed {
			if len(events) >= 2*s.maxEvents {
				return nil, newError(domain.ErrorKindCaptureLimit, op, "event ledger exceeds the event bound", nil)
			}
			prev := uint64(0)
			if len(events) > 0 {
				prev = events[len(events)-1].Seq
			}
			if err := validateEvent(e, prev, len(events) == 0, op); err != nil {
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
		e, err := parseLedgerLine(line, maxLineBytes, op)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, nil
}

// parseLedgerLine strictly decodes exactly one ledger line and is the single
// source of truth for what a durable line may be. ReadEvents uses it for
// every retained line; the bounded head and tail readers use it for the one
// line they need. Keeping one implementation means the append path cannot
// accept a shape the read path would reject.
func parseLedgerLine(line []byte, maxLineBytes int, op string) (domain.RunEvent, error) {
	if len(line) == 0 {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger contains an empty line", nil)
	}
	if len(line) > maxLineBytes {
		return domain.RunEvent{}, newError(domain.ErrorKindCaptureLimit, op, "event ledger line exceeds the size bound", nil)
	}
	if bytes.IndexByte(line, '\r') >= 0 {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line contains a carriage return", nil)
	}
	if !utf8.Valid(line) {
		// The store only writes valid UTF-8 (event details are sanitized by
		// internal/redact), so invalid UTF-8 here is tampering or damage,
		// never a shape the store produced. Rejecting it prevents
		// encoding/json from silently absorbing the corruption as U+FFFD.
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line is not valid UTF-8", nil)
	}
	if line[len(line)-1] != '}' {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has trailing content", nil)
	}
	if !topLevelIsObject(line) {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line is not a JSON object", nil)
	}
	if err := checkNoDuplicateKeys(line); err != nil {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has duplicate or malformed JSON keys", err)
	}
	var e domain.RunEvent
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line is malformed", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return domain.RunEvent{}, newError(domain.ErrorKindInvalidRecord, op, "event ledger line has trailing content", nil)
	}
	return e, nil
}

// firstLedgerLine returns the first complete line of a bounded prefix read.
// The second result is false when the window holds no complete line, which
// cannot happen for a file this store wrote and therefore means the durable
// bytes are not that file's shape.
func firstLedgerLine(data []byte) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
		return data[:idx], true
	}
	return nil, false
}

// lastLedgerLine returns the last complete line of a bounded suffix read.
// Because every line this store writes ends with '\n' and is at most
// maxLineBytes long, a suffix window of maxLineBytes+1 bytes always contains
// the final line complete.
func lastLedgerLine(data []byte) ([]byte, bool) {
	if len(data) == 0 {
		return nil, false
	}
	if data[len(data)-1] != '\n' {
		return nil, false
	}
	body := data[:len(data)-1]
	idx := bytes.LastIndexByte(body, '\n')
	return body[idx+1:], true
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
