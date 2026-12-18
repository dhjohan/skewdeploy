package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func TestAppendEventContiguousSequence(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	const n = 5
	for seq := uint64(1); seq <= n; seq++ {
		if err := s.AppendEvent(testBackground, id, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(seq=%d) = %v, want nil", seq, err)
		}
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != n {
		t.Fatalf("len(events) = %d, want %d", len(events), n)
	}
	for i, e := range events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, e.Seq, i+1)
		}
		if !e.Redacted {
			t.Fatalf("events[%d] is not marked redacted", i)
		}
	}
	raw := readRunFile(t, s, eventsFileName)
	if got := strings.Count(string(raw), "\n"); got != n {
		t.Fatalf("events.jsonl has %d lines, want %d", got, n)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("events.jsonl does not end with a newline")
	}
}

func TestAppendEventSyncsDirectoryOnlyWhenCreatingLedger(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{MaxEvents: 2})
	seedRunRecord(t, s)
	realSyncDir := s.syncDir
	calls := 0
	s.syncDir = func(root *os.Root, dir string) error {
		calls++
		if dir != runDir(testRunID) {
			t.Errorf("sync directory = %q, want %q", dir, runDir(testRunID))
		}
		return realSyncDir(root, dir)
	}

	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("first AppendEvent = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("directory syncs after first creation = %d, want 1", calls)
	}
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(2)); err != nil {
		t.Fatalf("second AppendEvent = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("directory syncs after append to existing ledger = %d, want still 1", calls)
	}

	// The third append rotates the full active file (one directory sync) and
	// creates its replacement (a second directory sync).
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(3)); err != nil {
		t.Fatalf("rotating AppendEvent = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("directory syncs after rotation and replacement creation = %d, want 3", calls)
	}
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(4)); err != nil {
		t.Fatalf("post-rotation AppendEvent = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("directory syncs after post-rotation append = %d, want still 3", calls)
	}
}

func TestAppendEventClassifiesLedgerDirectorySyncFailure(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	afterAppendCalled := false
	s.afterAppend = func() error {
		afterAppendCalled = true
		return nil
	}
	s.syncDir = func(*os.Root, string) error {
		return errors.New("injected directory sync fault")
	}

	err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1))
	requireStoreError(t, err, domain.ErrorKindStoreIOFailed)
	if !strings.Contains(err.Error(), "event ledger creation") {
		t.Fatalf("error = %q, want ledger-creation directory-sync detail", err)
	}
	if afterAppendCalled {
		t.Fatal("afterAppend ran after the directory-sync failure")
	}

	// Like an atomic rename's directory-sync failure, this failure does not
	// roll back the synced file. It is never reported as a successful append,
	// and a later append can continue from the retained sequence.
	events, readErr := s.ReadEvents(testBackground, testRunID)
	if readErr != nil {
		t.Fatalf("ReadEvents after sync failure = %v, want nil", readErr)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events after sync failure = %+v, want [seq 1]", events)
	}
	s.syncDir = syncDir
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(2)); err != nil {
		t.Fatalf("AppendEvent after clearing sync fault = %v, want nil", err)
	}
	events, readErr = s.ReadEvents(testBackground, testRunID)
	if readErr != nil || len(events) != 2 || events[1].Seq != 2 {
		t.Fatalf("events after recovery = %+v, err=%v; want [seq 1 seq 2]", events, readErr)
	}
}

func TestAppendEventRejectsDuplicateAndSkippedSeq(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent(1) = %v, want nil", err)
	}
	requireKind(t, s.AppendEvent(testBackground, id, nil, testEvent(1)), domain.ErrorKindInvalidRecord)
	requireKind(t, s.AppendEvent(testBackground, id, nil, testEvent(3)), domain.ErrorKindInvalidRecord)
	requireKind(t, s.AppendEvent(testBackground, id, nil, testEvent(0)), domain.ErrorKindInvalidRecord)

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want exactly [seq 1]", events)
	}
}

func TestAppendEventRejectsUnredactedAndOversizedDetail(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID

	unredacted := testEvent(1)
	unredacted.Redacted = false
	requireKind(t, s.AppendEvent(testBackground, id, nil, unredacted), domain.ErrorKindInvalidRecord)

	oversized := testEvent(1)
	oversized.Detail = strings.Repeat("x", domain.MaxEventDetailLen+1)
	requireKind(t, s.AppendEvent(testBackground, id, nil, oversized), domain.ErrorKindInvalidRecord)

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v, want empty", events)
	}
}

func TestAppendEventRejectsOversizedEncodedLine(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{MaxEventBytes: 64})
	seedRunRecord(t, s)
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(1)), domain.ErrorKindCaptureLimit)
}

func TestEventRotationKeepsTwoBoundedContiguousFiles(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 3})
	seedRunRecord(t, s)
	id := testRunID
	const n = 7
	for seq := uint64(1); seq <= n; seq++ {
		if err := s.AppendEvent(testBackground, id, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(seq=%d) = %v, want nil", seq, err)
		}
	}

	dir := runDirOnDisk(root, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir = %v, want nil", err)
	}
	var ledgerFiles []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "events") {
			ledgerFiles = append(ledgerFiles, e.Name())
		}
	}
	if len(ledgerFiles) != 2 {
		t.Fatalf("ledger files = %v, want exactly [events.jsonl events.previous.jsonl]", ledgerFiles)
	}

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	// After two rotations with MaxEvents=3 the retained window is seqs 4..7:
	// contiguous, first retained seq > 1, total bounded by 2*MaxEvents.
	if len(events) != 4 {
		t.Fatalf("len(events) = %d, want 4 (bounded by 2*MaxEvents=6)", len(events))
	}
	for i, e := range events {
		if e.Seq != uint64(i+4) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, e.Seq, i+4)
		}
	}

	prevRaw := readRunFile(t, s, eventsPreviousFileName)
	if got := strings.Count(string(prevRaw), "\n"); got != 3 {
		t.Fatalf("previous ledger has %d lines, want 3", got)
	}
	requireNoTempFiles(t, dir)
}

func TestRotationFailureKeepsOldLogReadableAndSequenceIntact(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{MaxEvents: 1})
	seedRunRecord(t, s)
	id := testRunID
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent(1) = %v, want nil", err)
	}

	s.beforeRotate = func() error { return errors.New("injected rotation fault") }
	err := s.AppendEvent(testBackground, id, nil, testEvent(2))
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	// The failed rotation must not damage the old log or the sequence.
	events, rerr := s.ReadEvents(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadEvents after failed rotation = %v, want nil", rerr)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events after failed rotation = %+v, want exactly [seq 1]", events)
	}
	raw := readRunFile(t, s, eventsFileName)
	if got := strings.Count(string(raw), "\n"); got != 1 {
		t.Fatalf("active ledger has %d lines after failed rotation, want 1", got)
	}

	// Once the fault is gone the append succeeds and the sequence continues.
	s.beforeRotate = nil
	if err := s.AppendEvent(testBackground, id, nil, testEvent(2)); err != nil {
		t.Fatalf("AppendEvent(2) after clearing fault = %v, want nil", err)
	}
	events, rerr = s.ReadEvents(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadEvents = %v, want nil", rerr)
	}
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("events = %+v, want [1 2]", events)
	}
}

func TestReadEventsCorruptLedgerIsClassifiedError(t *testing.T) {
	t.Parallel()

	line1, err := encodeJSONLine(testEvent(1))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	line2, err := encodeJSONLine(testEvent(2))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	gap1, err := encodeJSONLine(testEvent(1))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	gap3, err := encodeJSONLine(testEvent(3))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}

	cases := map[string]string{
		"truncated final line": string(line1) + string(line2)[:len(line2)-5],
		"missing trailing \\n": string(line1) + strings.TrimSuffix(string(line2), "\n"),
		"garbage line":         string(line1) + "garbage\n",
		"empty interior line":  string(line1) + "\n" + string(line2),
		"non-contiguous seqs":  string(gap1) + string(gap3),
		"unknown field":        strings.Replace(string(line1), "{", `{"bogus":1,`, 1) + string(line2),
		"unredacted record":    `{"seq":1,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT","redacted":false}` + "\n",
		"zero seq":             `{"seq":0,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT","redacted":true}` + "\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, root := newTestStore(t, Options{})
			id := testRunID
			dir := runDirOnDisk(root, id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("MkdirAll = %v, want nil", err)
			}
			if err := os.WriteFile(filepath.Join(dir, eventsFileName), []byte(content), 0o600); err != nil {
				t.Fatalf("WriteFile = %v, want nil", err)
			}

			events, err := s.ReadEvents(testBackground, id)
			// A corrupt ledger is never an empty success and never a partial
			// success: the error must be non-nil and no events returned.
			if err == nil {
				t.Fatalf("ReadEvents with %s succeeded (events=%+v), want classified error", name, events)
			}
			if events != nil {
				t.Fatalf("ReadEvents returned partial events %+v alongside error %v", events, err)
			}
			requireKind(t, err, domain.ErrorKindInvalidRecord)

			// The fixture plants a ledger without a record, so seed one now:
			// the append assertion below pins corruption classification, not
			// the record-before-events guard.
			if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
				t.Fatalf("seed WriteRecord = %v, want nil", err)
			}

			// Appending onto the corrupt log must fail and leave it unchanged.
			before := readRunFile(t, s, eventsFileName)
			requireKind(t, s.AppendEvent(testBackground, id, nil, testEvent(2)), domain.ErrorKindInvalidRecord)
			after := readRunFile(t, s, eventsFileName)
			if string(before) != string(after) {
				t.Fatalf("corrupt ledger was modified by a failed append")
			}
		})
	}
}

func TestReadEventsEmptyRunDir(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	// A run directory with no ledger yet reads as zero events, not an error
	// and not RECORD_NOT_FOUND (the run dir exists).
	if err := os.MkdirAll(runDirOnDisk(root, id), 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v, want empty", events)
	}

	// A run with no directory at all is a genuine absence.
	other := "run-9999-zzzz"
	if err := os.MkdirAll(runDirOnDisk(root, other), 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	if err := os.Remove(runDirOnDisk(root, other)); err != nil {
		t.Fatalf("Remove = %v, want nil", err)
	}
	_, err = s.ReadEvents(testBackground, other)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
}

func TestAppendEventRejectsTerminalRunClosed(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	lease := acquireTestLease(t, s, id)
	running := runningRecord(testRecord(t, id))
	if err := s.WriteRecord(testBackground, id, lease, running); err != nil {
		t.Fatalf("WriteRecord(RUNNING) = %v, want nil", err)
	}
	terminal := terminalRecord(running, running.UpdatedAt.Add(time.Minute))
	if err := s.WriteRecord(testBackground, id, lease, terminal); err != nil {
		t.Fatalf("WriteRecord(terminal) = %v, want nil", err)
	}

	before := readRunFile(t, s, eventsFileName)
	err := s.AppendEvent(testBackground, id, nil, testEvent(2))
	requireStoreError(t, err, domain.ErrorKindTerminalImmutable)
	after := readRunFile(t, s, eventsFileName)
	if string(after) != string(before) {
		t.Fatalf("terminal append changed the event ledger")
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want only the lease-acquire event", events)
	}
}

func TestAppendEventRejectsTerminalRecordWrittenInSameTransaction(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	lease := acquireTestLease(t, s, id)

	err := s.Mutate(testBackground, id, lease, func(tx *RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		running := runningRecord(current)
		if err := tx.WriteRecord(running); err != nil {
			return err
		}
		terminal := terminalRecord(running, running.UpdatedAt.Add(time.Minute))
		if err := tx.WriteRecord(terminal); err != nil {
			return err
		}
		return tx.AppendEvent(testEvent(2))
	})
	requireStoreError(t, err, domain.ErrorKindTerminalImmutable)

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want only the lease-acquire event", events)
	}
}

func TestAppendEventRejectsTerminalRunClosedWithinTransaction(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	lease := acquireTestLease(t, s, id)
	running := runningRecord(testRecord(t, id))
	if err := s.WriteRecord(testBackground, id, lease, running); err != nil {
		t.Fatalf("WriteRecord(RUNNING) = %v, want nil", err)
	}
	terminal := terminalRecord(running, running.UpdatedAt.Add(time.Minute))
	if err := s.WriteRecord(testBackground, id, lease, terminal); err != nil {
		t.Fatalf("WriteRecord(terminal) = %v, want nil", err)
	}

	before := readRunFile(t, s, eventsFileName)
	err := s.Mutate(testBackground, id, nil, func(tx *RunTx) error {
		return tx.AppendEvent(testEvent(2))
	})
	requireStoreError(t, err, domain.ErrorKindTerminalImmutable)
	if after := readRunFile(t, s, eventsFileName); string(after) != string(before) {
		t.Fatal("terminal append changed the event ledger")
	}
}

func TestAppendEventAllowsContiguousPreterminalTransactionEvents(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	lease := acquireTestLease(t, s, id)
	err := s.Mutate(testBackground, id, lease, func(tx *RunTx) error {
		for seq := uint64(2); seq <= 3; seq++ {
			if err := tx.AppendEvent(testEvent(seq)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 3 {
		t.Fatalf("len(events) = %d, want 3", len(events))
	}
	for i, event := range events {
		if event.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, event.Seq, i+1)
		}
	}
}

func terminalRecord(rec domain.RunRecord, finishedAt time.Time) domain.RunRecord {
	out := rec
	out.Status = domain.RunStatusCompleted
	out.Lease = nil
	out.UpdatedAt = finishedAt
	out.Terminal = &domain.TerminalRecord{
		Outcome:    domain.RunOutcomeCompleted,
		FinishedAt: finishedAt,
		Reason:     "done",
	}
	return out
}

func requireStoreError(t *testing.T, err error, kind domain.ErrorKind) {
	t.Helper()
	var storeErr *Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err = %T (%v), want *Error", err, err)
	}
	if storeErr.Kind != kind {
		t.Fatalf("kind = %q, want %q (err=%v)", storeErr.Kind, kind, err)
	}
	if storeErr.Op != opAppendEvent {
		t.Fatalf("op = %q, want %q (err=%v)", storeErr.Op, opAppendEvent, err)
	}
}
