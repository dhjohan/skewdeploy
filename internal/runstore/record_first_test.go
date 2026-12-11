package runstore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestAppendEventRequiresExistingRecord is the falsification case for the
// record-before-events invariant: appending to a run that was never created
// must fail with RECORD_NOT_FOUND and must not create durable state.
func TestAppendEventRequiresExistingRecord(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(1)), domain.ErrorKindRecordNotFound)

	// Nothing may have been created: an event must not bring a run into being.
	if _, err := os.Stat(runDirOnDisk(root, testRunID)); !os.IsNotExist(err) {
		t.Fatalf("append created a run directory, want no durable state (err=%v)", err)
	}
	_, rerr := s.ReadRecord(testBackground, testRunID)
	requireKind(t, rerr, domain.ErrorKindRecordNotFound)
}

// TestMutateAppendBeforeRecordFails pins the same invariant on the
// transactional path, which otherwise silently creates the run directory.
func TestMutateAppendBeforeRecordFails(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	err := s.Mutate(testBackground, testRunID, nil, func(tx *RunTx) error {
		return tx.AppendEvent(testEvent(1))
	})
	requireKind(t, err, domain.ErrorKindRecordNotFound)
	if _, err := os.Stat(filepath.Join(runDirOnDisk(root, testRunID), recordFileName)); !os.IsNotExist(err) {
		t.Fatalf("append-before-record wrote durable state, want none (err=%v)", err)
	}
}

// TestMutateCreateThenAppendWorks is the sanctioned order inside one critical
// section: the record comes first, then the event about it.
func TestMutateCreateThenAppendWorks(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	err := s.Mutate(testBackground, testRunID, nil, func(tx *RunTx) error {
		if err := tx.WriteRecord(testRecord(t, testRunID)); err != nil {
			return err
		}
		return tx.AppendEvent(testEvent(1))
	})
	if err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Status != domain.RunStatusCreated {
		t.Fatalf("status = %s, want CREATED", rec.Status)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want [seq 1]", events)
	}
}

// TestCreateRunDuplicateRejected pins the duplicate-create rule: a second
// create for the same run must not overwrite a live run.
func TestCreateRunDuplicateRejected(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	rec := testRecord(t, testRunID)
	if err := s.CreateRun(testBackground, rec); err != nil {
		t.Fatalf("CreateRun = %v, want nil", err)
	}
	// Mutating the record must not turn a later create into a fresh run.
	lease := acquireTestLease(t, s, testRunID)
	running := runningRecord(rec)
	if err := s.WriteRecord(testBackground, testRunID, lease, running); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	requireKind(t, s.CreateRun(testBackground, rec), domain.ErrorKindRunExists)

	got, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if got.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want the RUNNING record to have survived the duplicate create", got.Status)
	}
}

// TestCreateRunRequiresCreatedStatus pins that a run comes into being once, in
// the CREATED status.
func TestCreateRunRequiresCreatedStatus(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	running := runningRecord(testRecord(t, testRunID))
	requireKind(t, s.CreateRun(testBackground, running), domain.ErrorKindInvalidRecord)
}

// TestAppendAfterRecordRemovalFails verifies the guard is not a one-time
// check: removing the record makes the run appends fail again.
func TestAppendAfterRecordRemovalFails(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	if err := os.Remove(filepath.Join(runDirOnDisk(root, testRunID), recordFileName)); err != nil {
		t.Fatalf("Remove(run.json) = %v, want nil", err)
	}
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(2)), domain.ErrorKindRecordNotFound)
}

// TestEmptyRunRecordIsCorruptionNotAbsence verifies a zero-length run.json is
// reported as corruption rather than "no record yet", so a torn create cannot
// make a live run look non-existent.
func TestEmptyRunRecordIsCorruptionNotAbsence(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	if err := os.MkdirAll(runDirOnDisk(root, testRunID), 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	if err := os.WriteFile(filepath.Join(runDirOnDisk(root, testRunID), recordFileName), nil, 0o600); err != nil {
		t.Fatalf("WriteFile(empty run.json) = %v, want nil", err)
	}
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(1)), domain.ErrorKindInvalidRecord)
	requireKind(t, s.CreateRun(testBackground, testRecord(t, testRunID)), domain.ErrorKindInvalidRecord)
}
