package runstore

import (
	"errors"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// The tests in this file falsify the run-record integrity invariants: a
// terminal record cannot be overwritten, a new run cannot be born leased, a
// Heartbeat ledger failure carries the caller's operation, and case-variant
// duplicate JSON keys are rejected as smuggling.

// TestTerminalRecordCannotBeOverwritten pins that the record write path
// enforces terminal immutability. A terminal record carries no lease, so
// before this guard a caller presenting a nil lease passed the fence and could
// overwrite a finished run, resurrecting it — the one write path (events and
// resources already had guards) missing the terminal check.
func TestTerminalRecordCannotBeOverwritten(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	id := testRunID
	rec := testRecord(t, id)
	if err := s.WriteRecord(testBackground, id, nil, rec); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, id, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// The ordinary terminal transition: durable record is non-terminal here,
	// so writing the terminal record is allowed.
	finishRun(t, s, lease)

	// A subsequent write presenting a nil lease must not resurrect the run.
	revived := testRecord(t, id)
	err = s.WriteRecord(testBackground, id, nil, revived)
	requireKind(t, err, domain.ErrorKindTerminalImmutable)

	got, rerr := s.ReadRecord(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadRecord = %v, want nil", rerr)
	}
	if !got.Status.IsTerminal() {
		t.Fatalf("status = %q, want still terminal after rejected overwrite", got.Status)
	}
}

// TestCreateRunRejectsLeaseBearingRecord pins that AcquireLease is the only
// operation that installs a lease. ValidateRunRecord permits a lease on a
// CREATED record, so without an explicit check CreateRun would persist a
// born-leased record and bypass the acquire path's generation discipline.
func TestCreateRunRejectsLeaseBearingRecord(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	rec := testRecord(t, testRunID)
	rec.Lease = &domain.Lease{
		Holder:          testHolder,
		AcquiredAt:      testTime(),
		LastHeartbeatAt: testTime(),
		ExpiresAt:       testTime().Add(testTTL),
		Generation:      1,
	}
	err := s.CreateRun(testBackground, rec)
	requireKind(t, err, domain.ErrorKindInvalidRecord)
	if _, rerr := s.ReadRecord(testBackground, testRunID); rerr == nil {
		t.Fatal("CreateRun persisted a lease-bearing record")
	}
}

// TestHeartbeatLedgerFailureIsLabelledHeartbeat pins two things at once: a
// torn ledger head is classified as truncation (INVALID_RECORD), matching the
// tail reader and the repair path, and the failure carries the operation the
// caller actually invoked (heartbeat), not a fixed lease-family name. The
// append path reaches ledgerFirstSeq, which previously reported an oversized
// line (CAPTURE_LIMIT) and labelled the failure acquire-lease.
func TestHeartbeatLedgerFailureIsLabelledHeartbeat(t *testing.T) {
	t.Parallel()

	s, root, _ := newClockedStore(t)
	id := testRunID
	seedRunRecord(t, s)
	lease, err := s.AcquireLease(testBackground, id, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// Replace the healthy ledger with a torn head: an incomplete first line
	// with no newline, smaller than the read window — what a crash before the
	// first newline leaves.
	plantLedger(t, root, eventsFileName, []byte(`{"seq":1,"ts":"2026-`))

	err = s.Heartbeat(testBackground, id, lease, testTTL)
	if err == nil {
		t.Fatal("Heartbeat = nil, want a ledger failure")
	}
	var storeErr *Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err type = %T, want *Error", err)
	}
	if storeErr.Kind != domain.ErrorKindInvalidRecord {
		t.Fatalf("kind = %q, want INVALID_RECORD (truncation), not CAPTURE_LIMIT", storeErr.Kind)
	}
	if storeErr.Op != opHeartbeat {
		t.Fatalf("op = %q, want %q (the caller's operation)", storeErr.Op, opHeartbeat)
	}
}

// TestDurableInvalidUTF8RejectedAsCorruption pins that invalid UTF-8 in a
// durable file is classified as corruption instead of being absorbed. The
// store only ever writes valid UTF-8 (free text is sanitized by
// internal/redact), so invalid bytes here mean tampering or damage; before
// this check encoding/json silently replaced them with U+FFFD, returning a
// value that differs from the bytes on disk and hiding the damage.
func TestDurableInvalidUTF8RejectedAsCorruption(t *testing.T) {
	t.Parallel()

	t.Run("event line", func(t *testing.T) {
		t.Parallel()
		s, root, _ := newClockedStore(t)
		seedRunRecord(t, s)
		invalidLine := append(
			[]byte(`{"seq":1,"ts":"2026-12-10T12:00:00Z","type":"RUN_CREATED","detail":"`),
			0xff,
		)
		invalidLine = append(invalidLine, []byte(`","redacted":true}`)...)
		invalidLine = append(invalidLine, '\n')
		plantLedger(t, root, eventsFileName, invalidLine)
		if _, err := s.ReadEvents(testBackground, testRunID); err == nil {
			t.Fatal("ReadEvents = nil, want INVALID_RECORD for an invalid-UTF-8 line")
		} else {
			requireKind(t, err, domain.ErrorKindInvalidRecord)
		}
	})

	t.Run("run record", func(t *testing.T) {
		t.Parallel()
		s, root, _ := newClockedStore(t)
		seedRunRecord(t, s)
		invalid := append(
			[]byte(`{"schemaVersion":"skewdeploy.run.v1","runId":"run-0001-abcd","status":"CREATED","createdAt":"2026-12-10T12:00:00Z","updatedAt":"2026-12-10T12:00:00Z","error":{"kind":"COMMAND_FAILED","message":"`),
			0xff, 0xfe,
		)
		invalid = append(invalid, []byte(`"}}`)...)
		plantLedger(t, root, recordFileName, invalid)
		if _, err := s.ReadRecord(testBackground, testRunID); err == nil {
			t.Fatal("ReadRecord = nil, want INVALID_RECORD for an invalid-UTF-8 record")
		} else {
			requireKind(t, err, domain.ErrorKindInvalidRecord)
		}
	})
}

// TestCaseVariantDuplicateKeysRejected pins that the duplicate-key guard
// compares keys the way encoding/json resolves them to struct fields:
// case-insensitively. "runId" and "RunID" address the same field, so a
// document carrying both is the same smuggling attempt as an exact duplicate
// and must be rejected rather than decoded with the last value winning.
func TestCaseVariantDuplicateKeysRejected(t *testing.T) {
	t.Parallel()

	data := []byte(`{"schemaVersion":"skewdeploy.run.v1","runId":"run-0001-abcd","RunID":"run-9999-zzzz","status":"CREATED","createdAt":"2026-12-10T12:00:00Z","updatedAt":"2026-12-10T12:00:00Z"}`)
	var rec domain.RunRecord
	if err := decodeJSONValue(data, &rec); err == nil {
		t.Fatalf("decodeJSONValue = nil (RunID=%q), want a duplicate-key rejection", rec.RunID)
	}
}
