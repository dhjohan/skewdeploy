package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var allRunStatuses = []RunStatus{
	RunStatusCreated,
	RunStatusRunning,
	RunStatusCancelling,
	RunStatusCompleted,
	RunStatusFailed,
	RunStatusCancelled,
	RunStatusError,
}

func TestValidateRunTransitionMatrix(t *testing.T) {
	t.Parallel()

	for _, from := range allRunStatuses {
		for _, to := range allRunStatuses {
			err := ValidateRunTransition(from, to)

			allowed := false
			for _, candidate := range runTransitions[from] {
				if candidate == to {
					allowed = true
					break
				}
			}

			if allowed {
				if err != nil {
					t.Fatalf("ValidateRunTransition(%s, %s) = %v, want nil", from, to, err)
				}
				continue
			}

			var runErr *RunError
			if !errors.As(err, &runErr) {
				t.Fatalf("ValidateRunTransition(%s, %s) error type = %T, want *RunError", from, to, err)
			}
			want := ErrorKindInvalidTransition
			if from.IsTerminal() {
				want = ErrorKindTerminalImmutable
			}
			if runErr.Kind != want {
				t.Fatalf("ValidateRunTransition(%s, %s) kind = %q, want %q", from, to, runErr.Kind, want)
			}
		}
	}
}

func TestValidateRunTransitionRejectsUnknownStatus(t *testing.T) {
	t.Parallel()

	var runErr *RunError
	if err := ValidateRunTransition(RunStatus("PAUSED"), RunStatusRunning); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidTransition {
		t.Fatalf("unknown source err = %v, want INVALID_TRANSITION", err)
	}
	if err := ValidateRunTransition(RunStatusRunning, RunStatus("DONE")); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidTransition {
		t.Fatalf("unknown target err = %v, want INVALID_TRANSITION", err)
	}
}

func TestTerminalStatusIsImmutable(t *testing.T) {
	t.Parallel()

	terminal := []RunStatus{RunStatusCompleted, RunStatusFailed, RunStatusCancelled, RunStatusError}
	for _, from := range terminal {
		if !from.IsTerminal() {
			t.Fatalf("%s must be terminal", from)
		}
		for _, to := range allRunStatuses {
			if from.AllowsTransition(to) {
				t.Fatalf("%s must not allow transition to %s", from, to)
			}
			var runErr *RunError
			if err := ValidateRunTransition(from, to); !errors.As(err, &runErr) || runErr.Kind != ErrorKindTerminalImmutable {
				t.Fatalf("ValidateRunTransition(%s, %s) = %v, want TERMINAL_IMMUTABLE", from, to, err)
			}
		}
	}

	nonTerminal := []RunStatus{RunStatusCreated, RunStatusRunning, RunStatusCancelling}
	for _, from := range nonTerminal {
		if from.IsTerminal() {
			t.Fatalf("%s must not be terminal", from)
		}
	}
}

func TestCreatedCannotSkipToCompleted(t *testing.T) {
	t.Parallel()

	// Falsification case: CREATED must not be closable as a success outcome.
	var runErr *RunError
	if err := ValidateRunTransition(RunStatusCreated, RunStatusCompleted); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidTransition {
		t.Fatalf("CREATED -> COMPLETED = %v, want INVALID_TRANSITION", err)
	}
	if err := ValidateRunTransition(RunStatusCancelled, RunStatusCompleted); !errors.As(err, &runErr) || runErr.Kind != ErrorKindTerminalImmutable {
		t.Fatalf("CANCELLED -> COMPLETED = %v, want TERMINAL_IMMUTABLE", err)
	}
}

func TestRunOutcomeStatusMapping(t *testing.T) {
	t.Parallel()

	cases := map[RunOutcome]RunStatus{
		RunOutcomeCompleted: RunStatusCompleted,
		RunOutcomeFailed:    RunStatusFailed,
		RunOutcomeCancelled: RunStatusCancelled,
		RunOutcomeError:     RunStatusError,
	}
	for outcome, want := range cases {
		if !outcome.IsValid() {
			t.Fatalf("outcome %s must be valid", outcome)
		}
		if got := outcome.Status(); got != want {
			t.Fatalf("outcome %s status = %s, want %s", outcome, got, want)
		}
		if !want.IsTerminal() {
			t.Fatalf("outcome %s maps to non-terminal status %s", outcome, want)
		}
	}
	if RunOutcome("SKIPPED").IsValid() {
		t.Fatal("unknown outcome must not be valid")
	}
}

func TestNormalizeRunID(t *testing.T) {
	t.Parallel()

	valid := []string{
		"0123456789abcdef",
		"run-0123456789abcdef",
		strings.Repeat("a", RunIDMaxLen),
	}
	for _, id := range valid {
		got, err := NormalizeRunID(id)
		if err != nil {
			t.Fatalf("NormalizeRunID(%q) = %v, want nil", id, err)
		}
		if got != id {
			t.Fatalf("NormalizeRunID(%q) = %q", id, got)
		}
	}

	invalid := []string{
		"",
		"short",
		strings.Repeat("a", RunIDMaxLen+1),
		"UPPERCASEID",
		"-leadinghyphen",
		"trailinghyphen-",
		"../escape",
		"with/slash",
		`back\slash`,
		"with space",
		"with.dot",
		"dot..dot",
		"tab\tid",
	}
	for _, id := range invalid {
		var runErr *RunError
		if _, err := NormalizeRunID(id); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRunID {
			t.Fatalf("NormalizeRunID(%q) = %v, want INVALID_RUN_ID", id, err)
		}
	}
}

func testLease(t *testing.T) Lease {
	t.Helper()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	return Lease{
		Holder:          "holder-0123456789abcdef",
		AcquiredAt:      now,
		LastHeartbeatAt: now,
		ExpiresAt:       now.Add(time.Minute),
		Generation:      1,
	}
}

func TestValidateLease(t *testing.T) {
	t.Parallel()

	valid := testLease(t)
	if err := ValidateLease(&valid); err != nil {
		t.Fatalf("ValidateLease: %v", err)
	}

	var runErr *RunError
	if err := ValidateLease(nil); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("nil lease = %v, want INVALID_LEASE", err)
	}

	badHolder := testLease(t)
	badHolder.Holder = "Bad_Holder"
	if err := ValidateLease(&badHolder); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("bad holder = %v, want INVALID_LEASE", err)
	}

	zeroGen := testLease(t)
	zeroGen.Generation = 0
	if err := ValidateLease(&zeroGen); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("zero generation = %v, want INVALID_LEASE", err)
	}

	heartbeatFirst := testLease(t)
	heartbeatFirst.LastHeartbeatAt = heartbeatFirst.AcquiredAt.Add(-time.Second)
	if err := ValidateLease(&heartbeatFirst); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("heartbeat before acquire = %v, want INVALID_LEASE", err)
	}

	expiredEarly := testLease(t)
	expiredEarly.ExpiresAt = expiredEarly.LastHeartbeatAt.Add(-time.Second)
	if err := ValidateLease(&expiredEarly); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("expiry before heartbeat = %v, want INVALID_LEASE", err)
	}

	zeroTime := testLease(t)
	zeroTime.ExpiresAt = time.Time{}
	if err := ValidateLease(&zeroTime); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("zero expiry = %v, want INVALID_LEASE", err)
	}
}

func TestLeaseExpiryUsesInjectedClock(t *testing.T) {
	t.Parallel()

	lease := testLease(t)
	now := lease.AcquiredAt

	if lease.Expired(now) {
		t.Fatal("a lease acquired at now must not be expired at now")
	}
	if lease.Expired(lease.LastHeartbeatAt) {
		t.Fatal("a lease must not be expired at its last heartbeat")
	}
	if !lease.Expired(lease.ExpiresAt) {
		t.Fatal("a lease must be expired at its expiry instant")
	}
	if !lease.Expired(lease.ExpiresAt.Add(time.Nanosecond)) {
		t.Fatal("a lease must be expired after its expiry instant")
	}
}

func TestNewRunRecordAndValidate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	record, err := NewRunRecord("0123456789abcdef", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}
	if record.Status != RunStatusCreated {
		t.Fatalf("status = %s, want CREATED", record.Status)
	}
	if err := ValidateRunRecord(record); err != nil {
		t.Fatalf("ValidateRunRecord: %v", err)
	}

	var runErr *RunError
	if _, err := NewRunRecord("../escape", now); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRunID {
		t.Fatalf("NewRunRecord bad id = %v, want INVALID_RUN_ID", err)
	}
	if _, err := NewRunRecord("0123456789abcdef", time.Time{}); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("NewRunRecord zero time = %v, want INVALID_RECORD", err)
	}

	badVersion := record
	badVersion.SchemaVersion = "skewdeploy.run.v0"
	if err := ValidateRunRecord(badVersion); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("bad version = %v, want INVALID_RECORD", err)
	}

	badTimes := record
	badTimes.UpdatedAt = record.CreatedAt.Add(-time.Second)
	if err := ValidateRunRecord(badTimes); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("updatedAt before createdAt = %v, want INVALID_RECORD", err)
	}

	statusNoLease := record
	statusNoLease.Status = RunStatusRunning
	if err := ValidateRunRecord(statusNoLease); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("running without lease = %v, want INVALID_RECORD", err)
	}
}

func TestValidateRunRecordTerminalConsistency(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	record, err := NewRunRecord("0123456789abcdef", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}

	// A terminal status without a terminal record is infrastructure failure.
	terminalNoRecord := record
	terminalNoRecord.Status = RunStatusCompleted
	var runErr *RunError
	if err := ValidateRunRecord(terminalNoRecord); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("terminal without record = %v, want INVALID_RECORD", err)
	}

	// A terminal record on a non-terminal status is also infrastructure failure.
	nonTerminal := record
	nonTerminal.Status = RunStatusRunning
	nonTerminal.Lease = &Lease{
		Holder:          "holder-0123456789abcdef",
		AcquiredAt:      now,
		LastHeartbeatAt: now,
		ExpiresAt:       now.Add(time.Minute),
		Generation:      1,
	}
	nonTerminal.Terminal = &TerminalRecord{Outcome: RunOutcomeCompleted, FinishedAt: now}
	if err := ValidateRunRecord(nonTerminal); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("non-terminal with terminal record = %v, want INVALID_RECORD", err)
	}

	// A terminal status must not carry a lease.
	withLease := record
	withLease.Status = RunStatusError
	withLease.Terminal = &TerminalRecord{Outcome: RunOutcomeError, FinishedAt: now}
	withLease.Lease = nonTerminal.Lease
	if err := ValidateRunRecord(withLease); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidLease {
		t.Fatalf("terminal with lease = %v, want INVALID_LEASE", err)
	}

	// A mismatched outcome must never be persisted as that status.
	mismatch := withLease
	mismatch.Lease = nil
	mismatch.Terminal = &TerminalRecord{Outcome: RunOutcomeCompleted, FinishedAt: now}
	if err := ValidateRunRecord(mismatch); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("outcome mismatch = %v, want INVALID_RECORD", err)
	}

	finishedEarly := withLease
	finishedEarly.Lease = nil
	finishedEarly.Terminal = &TerminalRecord{Outcome: RunOutcomeError, FinishedAt: now.Add(-time.Minute)}
	if err := ValidateRunRecord(finishedEarly); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("finishedAt before createdAt = %v, want INVALID_RECORD", err)
	}
}

func TestValidateRunEventSequence(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	from := RunStatusCreated
	to := RunStatusRunning

	valid := RunEvent{
		Seq:      3,
		TS:       ts,
		Type:     RunEventStatusChanged,
		From:     &from,
		To:       &to,
		Detail:   "created by CLI",
		Redacted: true,
	}
	if err := ValidateRunEvent(valid, 2); err != nil {
		t.Fatalf("ValidateRunEvent: %v", err)
	}

	closeFailed := valid
	closeFailed.Type = RunEventResourceCloseFailed
	if !RunEventResourceCloseFailed.IsValid() {
		t.Fatal("LEDGER_RESOURCE_CLOSE_FAILED is not a valid event type")
	}
	// The wire value is a durable audit surface: appending to a ledger is
	// irreversible, so a rename would orphan every historical event.
	if got := string(RunEventResourceCloseFailed); got != "LEDGER_RESOURCE_CLOSE_FAILED" {
		t.Fatalf("LEDGER_RESOURCE_CLOSE_FAILED wire value = %q, want %q", got, "LEDGER_RESOURCE_CLOSE_FAILED")
	}
	if err := ValidateRunEvent(closeFailed, 2); err != nil {
		t.Fatalf("ValidateRunEvent(close failed): %v", err)
	}

	var runErr *RunError
	if err := ValidateRunEvent(valid, 4); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("non-contiguous sequence = %v, want INVALID_RECORD", err)
	}
	if err := ValidateRunEvent(valid, 2+1); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("sequence duplicate = %v, want INVALID_RECORD", err)
	}

	zeroSeq := valid
	zeroSeq.Seq = 0
	if err := ValidateRunEvent(zeroSeq, 0); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("zero sequence = %v, want INVALID_RECORD", err)
	}

	notRedacted := valid
	notRedacted.Redacted = false
	if err := ValidateRunEvent(notRedacted, 2); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unredacted event = %v, want INVALID_RECORD", err)
	}

	unbounded := valid
	unbounded.Detail = strings.Repeat("x", MaxEventDetailLen+1)
	if err := ValidateRunEvent(unbounded, 2); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unbounded detail = %v, want INVALID_RECORD", err)
	}

	unknownType := valid
	unknownType.Type = RunEventType("RUN_MAGIC")
	if err := ValidateRunEvent(unknownType, 2); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unknown event type = %v, want INVALID_RECORD", err)
	}

	unknownStatus := valid
	bad := RunStatus("PAUSED")
	unknownStatus.To = &bad
	if err := ValidateRunEvent(unknownStatus, 2); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unknown event status = %v, want INVALID_RECORD", err)
	}

	zeroTime := valid
	zeroTime.TS = time.Time{}
	if err := ValidateRunEvent(zeroTime, 2); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("zero timestamp = %v, want INVALID_RECORD", err)
	}
}

// TestFreeTextBoundsCountRunes pins that the free-text bounds are counted in
// runes, matching internal/redact, which bounds sanitized output by runes. A
// multi-byte value of exactly the bound is valid even though it encodes to
// several times the bound in bytes; one rune over is not. Before this the
// bounds were byte-based, so a bound-sized multi-byte reason or detail — the
// exact shape redact produces for non-ASCII input — was rejected as out of
// bounds, failing the terminal or resource write that carried it.
func TestFreeTextBoundsCountRunes(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var runErr *RunError

	// Terminal reason: MaxTerminalReasonLen multi-byte runes (3 bytes each)
	// is valid; one rune over is not.
	record, err := NewRunRecord("0123456789abcdef", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}
	record.Status = RunStatusCompleted
	record.Terminal = &TerminalRecord{
		Outcome:    RunOutcomeCompleted,
		FinishedAt: now,
		Reason:     strings.Repeat("界", MaxTerminalReasonLen),
	}
	if err := ValidateRunRecord(record); err != nil {
		t.Fatalf("terminal reason at the rune bound = %v, want valid", err)
	}
	if len(record.Terminal.Reason) <= MaxTerminalReasonLen {
		t.Fatalf("fixture sanity: %d bytes should exceed the %d-rune bound", len(record.Terminal.Reason), MaxTerminalReasonLen)
	}
	over := record
	over.Terminal = &TerminalRecord{
		Outcome:    RunOutcomeCompleted,
		FinishedAt: now,
		Reason:     strings.Repeat("界", MaxTerminalReasonLen+1),
	}
	if err := ValidateRunRecord(over); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("terminal reason one rune over = %v, want INVALID_RECORD", err)
	}

	// Event detail: same rune semantics.
	ts := now
	from := RunStatusCreated
	to := RunStatusRunning
	event := RunEvent{
		Seq:      1,
		TS:       ts,
		Type:     RunEventStatusChanged,
		From:     &from,
		To:       &to,
		Detail:   strings.Repeat("界", MaxEventDetailLen),
		Redacted: true,
	}
	if err := ValidateRunEvent(event, 0); err != nil {
		t.Fatalf("event detail at the rune bound = %v, want valid", err)
	}
	event.Detail = strings.Repeat("界", MaxEventDetailLen+1)
	if err := ValidateRunEvent(event, 0); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("event detail one rune over = %v, want INVALID_RECORD", err)
	}

	// Ledger close-error message: same rune semantics. A container kind keeps
	// this fixture's literals distinct from the volume-kind cases below.
	resource := LedgerResource{
		Key:       "container:0123456789abcdef",
		Kind:      "container",
		CreatedAt: now,
		CloseError: &ReportError{
			Kind:    ErrorKindCommandFailed,
			Message: strings.Repeat("界", MaxEventDetailLen),
		},
	}
	if err := ValidateLedgerResource(resource); err != nil {
		t.Fatalf("close error at the rune bound = %v, want valid", err)
	}
	resource.CloseError.Message = strings.Repeat("界", MaxEventDetailLen+1)
	if err := ValidateLedgerResource(resource); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("close error one rune over = %v, want INVALID_RECORD", err)
	}
}

func TestValidateLedgerResource(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	removed := now.Add(time.Minute)

	valid := LedgerResource{
		Key:       "snapshot:0123456789abcdef",
		Kind:      "snapshot",
		CreatedAt: now,
		DependsOn: []string{"index:0123456789abcdef"},
	}
	if err := ValidateLedgerResource(valid); err != nil {
		t.Fatalf("ValidateLedgerResource: %v", err)
	}

	verified := valid
	verified.RemovedAt = &removed
	verified.VerifiedRemoved = true
	if err := ValidateLedgerResource(verified); err != nil {
		t.Fatalf("ValidateLedgerResource verified: %v", err)
	}

	var runErr *RunError
	verifiedWithoutTime := verified
	verifiedWithoutTime.RemovedAt = nil
	if err := ValidateLedgerResource(verifiedWithoutTime); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("verified without removedAt = %v, want INVALID_RECORD", err)
	}

	unverified := verified
	unverified.VerifiedRemoved = false
	if err := ValidateLedgerResource(unverified); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("removedAt without verification = %v, want INVALID_RECORD", err)
	}

	selfDep := valid
	selfDep.DependsOn = []string{selfDep.Key}
	if err := ValidateLedgerResource(selfDep); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("self dependency = %v, want INVALID_RECORD", err)
	}

	tooMany := valid
	tooMany.DependsOn = make([]string, MaxLedgerDependencies+1)
	if err := ValidateLedgerResource(tooMany); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("dependency overflow = %v, want INVALID_RECORD", err)
	}

	badKey := valid
	badKey.Key = "../escape"
	if err := ValidateLedgerResource(badKey); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unsafe key = %v, want INVALID_RECORD", err)
	}

	badKind := valid
	badKind.Kind = "kind with spaces"
	if err := ValidateLedgerResource(badKind); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("unsafe kind = %v, want INVALID_RECORD", err)
	}
}

func TestValidateNewLedgerResourceRejectsBornDeadEntries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	removedAt := now.Add(time.Minute)

	valid := LedgerResource{Key: "volume:0123456789abcdef", Kind: "volume", CreatedAt: now}
	if err := ValidateNewLedgerResource(valid); err != nil {
		t.Fatalf("ValidateNewLedgerResource = %v, want nil", err)
	}

	var runErr *RunError
	// An entry that arrives already marked removed is born dead: nothing
	// exists to clean up, and the removal transition was consumed before it
	// happened. The general validator accepts it (the update path must), so the
	// creation path needs its own rule.
	bornDead := valid
	bornDead.RemovedAt = &removedAt
	bornDead.VerifiedRemoved = true
	if err := ValidateNewLedgerResource(bornDead); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("pre-removed entry = %v, want INVALID_RECORD", err)
	}
	// The inconsistency alone is not enough for the creation rule: a verified
	// flag without a removal time is still a born-dead entry.
	bornVerified := valid
	bornVerified.VerifiedRemoved = true
	if err := ValidateNewLedgerResource(bornVerified); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("verified entry = %v, want INVALID_RECORD", err)
	}
	bornCloseError := valid
	bornCloseError.CloseError = &ReportError{Kind: ErrorKindStoreIOFailed, Message: "failed before it existed"}
	if err := ValidateNewLedgerResource(bornCloseError); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("entry with a close error = %v, want INVALID_RECORD", err)
	}
	// The general contract still accepts the same entries: the update path
	// needs to be able to write them, which is why this rule lives beside it
	// rather than inside it.
	if err := ValidateLedgerResource(bornDead); err != nil {
		t.Fatalf("ValidateLedgerResource(born dead) = %v, want nil (the update path writes removed entries)", err)
	}
}

func TestValidateLedgerResourceSet(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	base := LedgerResource{Key: "index:0123456789abcdef", Kind: "index", CreatedAt: now}
	dependent := LedgerResource{
		Key:       "snapshot:0123456789abcdef",
		Kind:      "snapshot",
		CreatedAt: now,
		DependsOn: []string{base.Key},
	}

	// An empty set is valid: a run may legitimately record no resource.
	if err := ValidateLedgerResourceSet(nil); err != nil {
		t.Fatalf("ValidateLedgerResourceSet(nil) = %v, want nil", err)
	}
	if err := ValidateLedgerResourceSet([]LedgerResource{base, dependent}); err != nil {
		t.Fatalf("ValidateLedgerResourceSet = %v, want nil", err)
	}

	var runErr *RunError
	if err := ValidateLedgerResourceSet([]LedgerResource{dependent}); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("dangling dependency = %v, want INVALID_RECORD (a dependency is created before its dependent)", err)
	}

	dup := []LedgerResource{base, base}
	if err := ValidateLedgerResourceSet(dup); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("duplicate key = %v, want INVALID_RECORD", err)
	}

	badEntry := base
	badEntry.Kind = "kind with spaces"
	if err := ValidateLedgerResourceSet([]LedgerResource{badEntry}); !errors.As(err, &runErr) || runErr.Kind != ErrorKindInvalidRecord {
		t.Fatalf("per-entry violation = %v, want the per-entry INVALID_RECORD to propagate", err)
	}

	overflow := make([]LedgerResource, MaxResourcesPerRun+1)
	for i := range overflow {
		overflow[i] = LedgerResource{
			Key:       fmt.Sprintf("volume:%032d", i),
			Kind:      "volume",
			CreatedAt: now,
		}
	}
	if err := ValidateLedgerResourceSet(overflow); !errors.As(err, &runErr) || runErr.Kind != ErrorKindCaptureLimit {
		t.Fatalf("over-count = %v, want CAPTURE_LIMIT", err)
	}
}

// Shared names for the close-ordering fixtures: the values repeat across the
// table, the permutation test, and the invalid-set test.
const (
	closeOrderTestKind = "test"
	closeOrderKeyA     = "volume:a"
	closeOrderKeyB     = "volume:b"
	closeOrderKeyC     = "volume:c"
	closeOrderKeyD     = "volume:d"
	closeOrderKeyM     = "volume:m"
	closeOrderKeyZ     = "volume:z"
)

func TestLedgerCloseOrder(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	resource := func(key string, deps ...string) LedgerResource {
		return LedgerResource{Key: key, Kind: closeOrderTestKind, CreatedAt: now, DependsOn: deps}
	}

	removedAt := now.Add(time.Minute)
	removedRoot := resource(closeOrderKeyA)
	removedRoot.RemovedAt = &removedAt
	removedRoot.VerifiedRemoved = true

	tests := []struct {
		name string
		set  []LedgerResource
		want []string
	}{
		{
			name: "empty",
			want: []string{},
		},
		{
			name: "singleton",
			set:  []LedgerResource{resource(closeOrderKeyA)},
			want: []string{closeOrderKeyA},
		},
		{
			name: "chain",
			set: []LedgerResource{
				resource(closeOrderKeyA),
				resource(closeOrderKeyB, closeOrderKeyA),
				resource(closeOrderKeyC, closeOrderKeyB),
			},
			want: []string{closeOrderKeyC, closeOrderKeyB, closeOrderKeyA},
		},
		{
			name: "diamond",
			set: []LedgerResource{
				resource(closeOrderKeyA),
				resource(closeOrderKeyB, closeOrderKeyA),
				resource(closeOrderKeyC, closeOrderKeyA),
				resource(closeOrderKeyD, closeOrderKeyB, closeOrderKeyC),
			},
			want: []string{closeOrderKeyD, closeOrderKeyB, closeOrderKeyC, closeOrderKeyA},
		},
		{
			name: "independent lexical ties",
			set: []LedgerResource{
				resource(closeOrderKeyZ),
				resource(closeOrderKeyA),
				resource(closeOrderKeyM),
			},
			want: []string{closeOrderKeyA, closeOrderKeyM, closeOrderKeyZ},
		},
		{
			name: "already removed entries stay in the graph",
			set: []LedgerResource{
				removedRoot,
				resource(closeOrderKeyB, closeOrderKeyA),
				resource(closeOrderKeyC, closeOrderKeyB),
			},
			want: []string{closeOrderKeyC, closeOrderKeyB, closeOrderKeyA},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := LedgerCloseOrder(tc.set)
			if err != nil {
				t.Fatalf("LedgerCloseOrder = %v, want nil", err)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("order = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLedgerCloseOrderIgnoresInputPermutation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	resource := func(key string, deps ...string) LedgerResource {
		return LedgerResource{Key: key, Kind: closeOrderTestKind, CreatedAt: now, DependsOn: deps}
	}

	sets := [][]LedgerResource{
		{
			resource(closeOrderKeyA),
			resource(closeOrderKeyB, closeOrderKeyA),
			resource(closeOrderKeyC, closeOrderKeyB),
		},
		{
			resource(closeOrderKeyA),
			resource(closeOrderKeyB, closeOrderKeyA),
			resource(closeOrderKeyC, closeOrderKeyA),
			resource(closeOrderKeyD, closeOrderKeyB, closeOrderKeyC),
		},
		{
			resource(closeOrderKeyZ),
			resource(closeOrderKeyA),
			resource(closeOrderKeyM),
		},
	}
	for _, set := range sets {
		want, err := LedgerCloseOrder(set)
		if err != nil {
			t.Fatalf("LedgerCloseOrder = %v, want nil", err)
		}
		forEachLedgerPermutation(set, func(permuted []LedgerResource) {
			got, err := LedgerCloseOrder(permuted)
			if err != nil {
				t.Fatalf("LedgerCloseOrder(permuted) = %v, want nil", err)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("permuted order = %v, want %v (input %v)", got, want, permuted)
			}
		})
	}
}

func TestLedgerCloseOrderRejectsInvalidSets(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	resource := func(key string, deps ...string) LedgerResource {
		return LedgerResource{Key: key, Kind: closeOrderTestKind, CreatedAt: now, DependsOn: deps}
	}

	removedAt := now.Add(time.Minute)
	removedCycle := resource(closeOrderKeyA, closeOrderKeyB)
	removedCycle.RemovedAt = &removedAt
	removedCycle.VerifiedRemoved = true

	overflow := make([]LedgerResource, MaxResourcesPerRun+1)
	for i := range overflow {
		overflow[i] = resource(fmt.Sprintf("volume:%032d", i))
	}

	tests := []struct {
		name string
		set  []LedgerResource
		kind ErrorKind
	}{
		{
			name: "cycle",
			set: []LedgerResource{
				resource(closeOrderKeyA, closeOrderKeyB),
				resource(closeOrderKeyB, closeOrderKeyA),
			},
			kind: ErrorKindInvalidRecord,
		},
		{
			name: "cycle including an already removed entry",
			set: []LedgerResource{
				removedCycle,
				resource(closeOrderKeyB, closeOrderKeyA),
			},
			kind: ErrorKindInvalidRecord,
		},
		{
			name: "dangling dependency",
			set:  []LedgerResource{resource(closeOrderKeyB, closeOrderKeyA)},
			kind: ErrorKindInvalidRecord,
		},
		{
			name: "duplicate key",
			set: []LedgerResource{
				resource(closeOrderKeyA),
				resource(closeOrderKeyA),
			},
			kind: ErrorKindInvalidRecord,
		},
		{
			name: "malformed entry",
			set:  []LedgerResource{resource("../escape")},
			kind: ErrorKindInvalidRecord,
		},
		{
			name: "bound overflow",
			set:  overflow,
			kind: ErrorKindCaptureLimit,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			order, err := LedgerCloseOrder(tc.set)
			if order != nil {
				t.Fatalf("order = %v, want no usable order", order)
			}
			var runErr *RunError
			if !errors.As(err, &runErr) || runErr.Kind != tc.kind {
				t.Fatalf("LedgerCloseOrder = %v, want %s", err, tc.kind)
			}
		})
	}
}

// forEachLedgerPermutation visits every ordering of set. The set is small
// enough that exhaustive permutation is cheaper than trusting one fixture
// order to catch map- or input-order dependence.
func forEachLedgerPermutation(set []LedgerResource, visit func([]LedgerResource)) {
	items := append([]LedgerResource(nil), set...)
	var walk func(int)
	walk = func(i int) {
		if i == len(items) {
			visit(append([]LedgerResource(nil), items...))
			return
		}
		for j := i; j < len(items); j++ {
			items[i], items[j] = items[j], items[i]
			walk(i + 1)
			items[i], items[j] = items[j], items[i]
		}
	}
	walk(0)
}

// forbiddenReportJSON lists JSON fragments no public report may contain: no
// compatibility verdict, no skew naming. Shared so the literal is not
// repeated across the report tests (goconst).
var forbiddenReportJSON = []string{`"PASS"`, `"FAIL"`, `"verdict"`, `"skew"`, `"COMPATIBLE"`, `"INCOMPATIBLE"`}

func TestRunReportsNeverContainVerdictOrHostPath(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	record, err := NewRunRecord("0123456789abcdef", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}
	record.Status = RunStatusCompleted
	record.Terminal = &TerminalRecord{Outcome: RunOutcomeCompleted, FinishedAt: now, Reason: "run finished"}

	reports := []RunReport{
		NewRunReport(record),
		{
			SchemaVersion: RunReportSchemaVersion,
			RunID:         "0123456789abcdef",
			Status:        RunStatusError,
			Error:         &ReportError{Kind: ErrorKindRecordNotFound, Message: "run not found"},
		},
	}

	for _, report := range reports {
		encoded, err := json.Marshal(report)
		if err != nil {
			t.Fatalf("marshal report: %v", err)
		}
		text := string(encoded)
		for _, forbidden := range forbiddenReportJSON {
			if strings.Contains(text, forbidden) {
				t.Fatalf("run report contains forbidden field/value %q: %s", forbidden, text)
			}
		}
		if strings.Contains(text, `C:\`) || strings.Contains(text, `\`) {
			t.Fatalf("run report contains a host path: %s", text)
		}
		if report.SchemaVersion != RunReportSchemaVersion {
			t.Fatalf("schema version = %q, want %q", report.SchemaVersion, RunReportSchemaVersion)
		}
	}

	// Structural falsification: no durable contract field may name a verdict.
	for _, sample := range []any{
		RunRecord{}, RunEvent{}, LedgerResource{}, RunReport{}, RunListReport{}, Lease{}, TerminalRecord{},
	} {
		rt := reflect.TypeOf(sample)
		for i := 0; i < rt.NumField(); i++ {
			name := strings.ToLower(rt.Field(i).Name)
			for _, forbidden := range []string{"verdict", "pass", "skew", "compatible"} {
				if strings.Contains(name, forbidden) {
					t.Fatalf("field %s.%s names a verdict concept", rt.Name(), rt.Field(i).Name)
				}
			}
		}
	}
}

func TestNewRunListReportIsPathFreeAndOrdered(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	first, err := NewRunRecord("run-0001-abcd", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}
	second, err := NewRunRecord("run-0002-efgh", now)
	if err != nil {
		t.Fatalf("NewRunRecord: %v", err)
	}

	list := NewRunListReport([]RunReport{NewRunReport(first), NewRunReport(second)})
	if list.SchemaVersion != RunListSchemaVersion {
		t.Fatalf("schema version = %q, want %q", list.SchemaVersion, RunListSchemaVersion)
	}
	if len(list.Runs) != 2 || list.Runs[0].RunID != "run-0001-abcd" || list.Runs[1].RunID != "run-0002-efgh" {
		t.Fatalf("list runs = %+v, want the caller's order preserved", list.Runs)
	}

	encoded, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal list report: %v", err)
	}
	text := string(encoded)
	for _, forbidden := range forbiddenReportJSON {
		if strings.Contains(text, forbidden) {
			t.Fatalf("run list report contains forbidden field/value %q: %s", forbidden, text)
		}
	}
	if strings.Contains(text, `C:\`) || strings.Contains(text, `\`) {
		t.Fatalf("run list report contains a host path: %s", text)
	}
}

func TestRunErrorIsBoundedAndClassified(t *testing.T) {
	t.Parallel()

	var runErr *RunError
	err := error(newRunError(ErrorKindStoreLocked, "state directory is locked"))
	if !errors.As(err, &runErr) {
		t.Fatalf("error type = %T, want *RunError", err)
	}
	if runErr.Kind != ErrorKindStoreLocked {
		t.Fatalf("kind = %q, want STORE_LOCKED", runErr.Kind)
	}
	if strings.Contains(runErr.Error(), "\n") {
		t.Fatalf("run error must be single-line: %q", runErr.Error())
	}

	empty := &RunError{Kind: ErrorKindRecordNotFound}
	if empty.Error() != opRun {
		t.Fatalf("empty detail error = %q, want %q", empty.Error(), opRun)
	}
}
