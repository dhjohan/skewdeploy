package run_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestListOnEmptyStore: a store with no runs lists as an empty report, not an
// error — `run list` on a fresh state root must succeed.
func TestListOnEmptyStore(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)

	rep, err := m.List(testBackground)
	if err != nil {
		t.Fatalf("List = %v, want nil on an empty store", err)
	}
	if rep.SchemaVersion != domain.RunListSchemaVersion {
		t.Fatalf("schemaVersion = %q, want %q", rep.SchemaVersion, domain.RunListSchemaVersion)
	}
	if len(rep.Runs) != 0 {
		t.Fatalf("runs = %+v, want empty", rep.Runs)
	}
}

// TestListReturnsAllRunsSorted: every run is listed in sorted run-id order
// with its projected report; the listing is the durable set, nothing more.
func TestListReturnsAllRunsSorted(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	for _, id := range []string{testRunID3, testRunID2} {
		if _, err := m.Create(testBackground, id); err != nil {
			t.Fatalf("Create(%s) = %v, want nil", id, err)
		}
	}
	startTestRun(t, m) // creates testRunID and takes it to RUNNING

	rep, err := m.List(testBackground)
	if err != nil {
		t.Fatalf("List = %v, want nil", err)
	}
	got := make([]string, 0, len(rep.Runs))
	statusByID := map[string]domain.RunStatus{}
	for _, r := range rep.Runs {
		got = append(got, r.RunID)
		statusByID[r.RunID] = r.Status
	}
	want := []string{testRunID, testRunID2, testRunID3}
	if !slices.Equal(got, want) {
		t.Fatalf("run ids = %v, want %v", got, want)
	}
	if statusByID[testRunID] != domain.RunStatusRunning {
		t.Fatalf("status of %s = %s, want RUNNING", testRunID, statusByID[testRunID])
	}
	for _, id := range []string{testRunID2, testRunID3} {
		if statusByID[id] != domain.RunStatusCreated {
			t.Fatalf("status of %s = %s, want CREATED", id, statusByID[id])
		}
	}
}

// TestListFailsClosedOnCorruptRecord is the falsification case for "skip what
// you cannot read": one corrupt record must fail the whole listing, never be
// dropped from it.
func TestListFailsClosedOnCorruptRecord(t *testing.T) {
	now := testNow()
	m, root := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Create(testBackground, testRunID2); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	// "runs" is the durable layout name below the state root (unexported in
	// runstore, spelled out here like the other run tests do).
	corrupt := filepath.Join(root, "runs", testRunID2, "run.json")
	if err := os.WriteFile(corrupt, []byte("{garbage"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) = %v, want nil", corrupt, err)
	}

	_, err := m.List(testBackground)
	requireRunstoreKind(t, err, domain.ErrorKindInvalidRecord)
}

// TestListNilContext: a nil context is refused like every other manager
// operation, before anything is read.
func TestListNilContext(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)

	//nolint:staticcheck // deliberately passing a nil context to pin the refusal
	_, err := m.List(nil)
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)
}

// TestListAfterStoreClosed: a closed store refuses the listing with
// STORE_CLOSED.
func TestListAfterStoreClosed(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if err := m.CloseStore(testBackground); err != nil {
		t.Fatalf("CloseStore = %v, want nil", err)
	}

	_, err := m.List(testBackground)
	requireRunstoreKind(t, err, domain.ErrorKindStoreClosed)
}
