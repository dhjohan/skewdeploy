package runstore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// tornTail is an incomplete final ledger line: valid JSON prefix, no newline,
// which is exactly what a crash between the append write and its sync leaves.
const tornTail = `{"seq":99,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT"`

// plantLedger writes raw bytes to one of the test run's ledger files,
// bypassing the store so a fixture can describe a state the store would never
// write.
func plantLedger(t *testing.T, root, name string, content []byte) {
	t.Helper()
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatalf("WriteFile(%s) = %v, want nil", name, err)
	}
}

// appendTornTail appends an incomplete final line to the active ledger.
func appendTornTail(t *testing.T, root string) {
	t.Helper()
	p := filepath.Join(runDirOnDisk(root, testRunID), eventsFileName)
	//nolint:gosec // test-only: p is inside the run directory this test created in its own t.TempDir
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile for torn tail = %v, want nil", err)
	}
	if _, err := f.WriteString(tornTail); err != nil {
		t.Fatalf("WriteString torn tail = %v, want nil", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close torn tail = %v, want nil", err)
	}
}

func ledgerBytes(t *testing.T, root, name string) []byte {
	t.Helper()
	//nolint:gosec // test-only: the path is inside the run directory this test created in its own t.TempDir
	data, err := os.ReadFile(filepath.Join(runDirOnDisk(root, testRunID), name))
	if err != nil {
		t.Fatalf("ReadFile(%s) = %v, want nil", name, err)
	}
	return data
}

func requireLedgerAbsent(t *testing.T, root, name string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(runDirOnDisk(root, testRunID), name)); !os.IsNotExist(err) {
		t.Fatalf("ledger %s still present (err=%v), want removed", name, err)
	}
}

// TestRepairLedgerTruncatesOnlyPartialTail is the core recovery case: a crash
// that tore the final line must no longer wedge reads or appends, and only the
// torn bytes may be lost.
func TestRepairLedgerTruncatesOnlyPartialTail(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}
	appendTornTail(t, root)

	// Before repair the ledger fails closed, on reads and on appends.
	_, rerr := s.ReadEvents(testBackground, testRunID)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(4)), domain.ErrorKindInvalidRecord)

	report, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	if report.TruncatedBytes != int64(len(tornTail)) {
		t.Fatalf("TruncatedBytes = %d, want %d (only the torn tail)", report.TruncatedBytes, len(tornTail))
	}
	if report.RemovedActive {
		t.Fatalf("RemovedActive = true, want false (three complete lines survive)")
	}
	if report.LastSeq != 3 {
		t.Fatalf("LastSeq = %d, want 3", report.LastSeq)
	}

	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents after repair = %v, want nil", err)
	}
	if len(events) != 3 || events[2].Seq != 3 {
		t.Fatalf("events = %+v, want exactly seq 1..3", events)
	}
	// The append path is unwedged and resumes at the reported sequence.
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(report.LastSeq+1)); err != nil {
		t.Fatalf("AppendEvent after repair = %v, want nil", err)
	}
	requireNoTempFiles(t, runDirOnDisk(root, testRunID))
}

func TestRepairLedgerIsIdempotent(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	appendTornTail(t, root)

	if _, err := s.RepairLedger(testBackground, testRunID, nil); err != nil {
		t.Fatalf("first RepairLedger = %v, want nil", err)
	}
	after := ledgerBytes(t, root, eventsFileName)

	second, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("second RepairLedger = %v, want nil", err)
	}
	if second.TruncatedBytes != 0 || second.RemovedActive || second.LastSeq != 1 {
		t.Fatalf("second report = %+v, want a no-op retaining seq 1", second)
	}
	// Byte-identical: a repair that rewrites a healthy ledger is a defect
	// even when it reports success.
	if string(after) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("idempotent repair changed ledger bytes")
	}
}

func TestRepairLedgerIsDeterministic(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	appendTornTail(t, root)
	torn := ledgerBytes(t, root, eventsFileName)

	first, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("first RepairLedger = %v, want nil", err)
	}
	repaired := ledgerBytes(t, root, eventsFileName)

	// Replant the identical torn fixture and repair again: same bytes in,
	// same bytes out, same report.
	plantLedger(t, root, eventsFileName, torn)
	second, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("second RepairLedger = %v, want nil", err)
	}
	if first != second {
		t.Fatalf("reports differ: %+v vs %+v", first, second)
	}
	if string(repaired) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("identical torn fixture repaired to different bytes")
	}
}

func TestRepairLedgerInteriorCorruptionIsFatalAndUnchanged(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	line1, err := encodeJSONLine(testEvent(1))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	// Corruption in the interior plus a torn tail: repair must not use the
	// torn tail as an excuse to accept a corrupt history.
	content := append(append([]byte{}, line1...), []byte("not json\n")...)
	content = append(content, line1...)
	content = append(content, []byte(tornTail)...)
	plantLedger(t, root, eventsFileName, content)

	_, rerr := s.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)
	if string(content) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("failed repair modified the corrupt ledger")
	}
	_, readErr := s.ReadEvents(testBackground, testRunID)
	requireKind(t, readErr, domain.ErrorKindInvalidRecord)
}

func TestRepairLedgerNewlineTerminatedCorruptTailIsFatal(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	line1, err := encodeJSONLine(testEvent(1))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	// A newline-terminated but invalid final line is a foreign writer, not a
	// torn append: a single O_APPEND write that reached its newline carried
	// the whole line with it.
	content := append(append([]byte{}, line1...), []byte(`{"seq":2,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT","redacted":false}`+"\n")...)
	plantLedger(t, root, eventsFileName, content)

	_, rerr := s.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)
	if string(content) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("repair rewrote a tampered ledger")
	}
}

func TestRepairLedgerTornFirstAppendMakesRunAppendable(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	// A crash between O_CREATE and the first write leaves only a partial
	// line, so there is no valid content to retain.
	plantLedger(t, root, eventsFileName, []byte(tornTail))

	report, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	if !report.RemovedActive {
		t.Fatalf("RemovedActive = false, want true (nothing valid to retain)")
	}
	if report.TruncatedBytes != int64(len(tornTail)) {
		t.Fatalf("TruncatedBytes = %d, want %d", report.TruncatedBytes, len(tornTail))
	}
	if report.LastSeq != 0 {
		t.Fatalf("LastSeq = %d, want 0", report.LastSeq)
	}
	requireLedgerAbsent(t, root, eventsFileName)

	// The repaired state is "no active ledger", which the read path accepts,
	// and the run can be appended to from the beginning.
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent after repair = %v, want nil", err)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want exactly seq 1", events)
	}
}

func TestRepairLedgerRemovesPresentEmptyActiveFile(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 2})
	seedRunRecord(t, s)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}
	// A crash between O_CREATE and the write leaves a zero-length active
	// file. The previous file still owns the retained sequence.
	plantLedger(t, root, eventsFileName, nil)

	report, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	if !report.RemovedActive || report.TruncatedBytes != 0 {
		t.Fatalf("report = %+v, want the empty active file removed with no truncation", report)
	}
	if report.LastSeq != 2 {
		t.Fatalf("LastSeq = %d, want 2 from the rotated-out ledger", report.LastSeq)
	}
	requireLedgerAbsent(t, root, eventsFileName)

	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 2 || events[1].Seq != 2 {
		t.Fatalf("events = %+v, want seq 1..2 from the previous ledger", events)
	}
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(3)); err != nil {
		t.Fatalf("AppendEvent after repair = %v, want nil", err)
	}
}

func TestRepairLedgerAcrossRotationKeepsContiguity(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 2})
	seedRunRecord(t, s)
	for seq := uint64(1); seq <= 4; seq++ {
		if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}
	appendTornTail(t, root)

	report, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	if report.LastSeq != 4 {
		t.Fatalf("LastSeq = %d, want 4", report.LastSeq)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents after repair = %v, want nil", err)
	}
	if len(events) != 4 {
		t.Fatalf("len(events) = %d, want 4", len(events))
	}
	for i, e := range events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d (rotation must not break contiguity)", i, e.Seq, i+1)
		}
	}
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(5)); err != nil {
		t.Fatalf("AppendEvent after repair = %v, want nil", err)
	}
}

func TestRepairLedgerPreviousFileCorruptionIsFatal(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 2})
	seedRunRecord(t, s)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}
	// The rotated-out file is corrupt. A torn tail can never legitimately
	// live there, so this is tampering and must not be repaired away. The
	// corruption keeps the line count so the failure is malformed content,
	// not the line bound.
	corrupt := ledgerBytes(t, root, eventsPreviousFileName)
	corrupt[0] = 'X'
	plantLedger(t, root, eventsPreviousFileName, corrupt)
	activeBefore := ledgerBytes(t, root, eventsFileName)
	corruptPrev := ledgerBytes(t, root, eventsPreviousFileName)

	_, rerr := s.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)
	if string(activeBefore) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("repair rewrote the active ledger while the previous file was corrupt")
	}
	if string(corruptPrev) != string(ledgerBytes(t, root, eventsPreviousFileName)) {
		t.Fatalf("repair rewrote the corrupt previous ledger")
	}
}

func TestRepairLedgerRequiresRecord(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	// A ledger planted without a record: the record-first invariant applies
	// to repair too, and repair must not create durable state for the run.
	plantLedger(t, root, eventsFileName, []byte(tornTail))
	_, err := s.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, err, domain.ErrorKindRecordNotFound)

	_, err = s.RepairLedger(testBackground, "run-4242-zzzz", nil)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
	if _, serr := os.Stat(runDirOnDisk(root, "run-4242-zzzz")); !os.IsNotExist(serr) {
		t.Fatalf("repair created a run directory for a non-existent run (err=%v)", serr)
	}
}

func TestRepairLedgerRefusesNonRegularLedger(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	if err := os.MkdirAll(filepath.Join(runDirOnDisk(root, testRunID), eventsFileName), 0o700); err != nil {
		t.Fatalf("MkdirAll(events.jsonl) = %v, want nil", err)
	}
	_, err := s.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, err, domain.ErrorKindStoreIOFailed)
}

func TestRepairLedgerWhileLockHeldIsStoreLocked(t *testing.T) {
	t.Parallel()

	s1, s2 := openTwoStores(t)
	if err := s1.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lock, err := s1.WithLock(testBackground, testRunID)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}
	_, rerr := s2.RepairLedger(testBackground, testRunID, nil)
	requireKind(t, rerr, domain.ErrorKindStoreLocked)
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
	if _, err := s2.RepairLedger(testBackground, testRunID, nil); err != nil {
		t.Fatalf("RepairLedger after release = %v, want nil", err)
	}
}

func TestRepairLedgerOnCleanLedgerIsNoOp(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	// No ledger at all: nothing to repair, and repair must not create one.
	report, err := s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger with no ledger = %v, want nil", err)
	}
	if report.LastSeq != 0 || report.TruncatedBytes != 0 || report.RemovedActive {
		t.Fatalf("report = %+v, want zero", report)
	}
	requireLedgerAbsent(t, root, eventsFileName)

	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	before := ledgerBytes(t, root, eventsFileName)
	report, err = s.RepairLedger(testBackground, testRunID, nil)
	if err != nil {
		t.Fatalf("RepairLedger on clean ledger = %v, want nil", err)
	}
	if report.TruncatedBytes != 0 || report.RemovedActive || report.LastSeq != 1 {
		t.Fatalf("report = %+v, want a no-op retaining seq 1", report)
	}
	if string(before) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("repair rewrote a healthy ledger")
	}
}

func TestReadEventsStillFailClosedOnUnrepairedTail(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	appendTornTail(t, root)
	torn := ledgerBytes(t, root, eventsFileName)

	// Reads never repair: the crash evidence stays in place until the
	// explicit repair runs, so a caller cannot silently lose the torn line.
	_, err := s.ReadEvents(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindInvalidRecord)
	if string(torn) != string(ledgerBytes(t, root, eventsFileName)) {
		t.Fatalf("ReadEvents modified the torn ledger")
	}
}
