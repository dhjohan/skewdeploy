package runstore

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestListRunsOnEmptyStore: a fresh state root has no runs, and listing is an
// empty list, not an error — `run list` on a new store must succeed.
func TestListRunsOnEmptyStore(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t, Options{})

	ids, err := s.ListRuns(testBackground)
	if err != nil {
		t.Fatalf("ListRuns = %v, want nil on an empty store", err)
	}
	if len(ids) != 0 {
		t.Fatalf("ListRuns = %v, want empty", ids)
	}
}

// TestListRunsReturnsSortedRunIDs: every created run is listed, sorted, and
// normalized — the listing is the durable set, nothing more.
func TestListRunsReturnsSortedRunIDs(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t, Options{})
	for _, id := range []string{"run-0003-cdef", testRunID, "run-0002-efgh"} {
		if err := s.CreateRun(testBackground, testRecord(t, id)); err != nil {
			t.Fatalf("CreateRun(%s) = %v, want nil", id, err)
		}
	}

	ids, err := s.ListRuns(testBackground)
	if err != nil {
		t.Fatalf("ListRuns = %v, want nil", err)
	}
	want := []string{testRunID, "run-0002-efgh", "run-0003-cdef"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ListRuns = %v, want %v", ids, want)
	}
}

// TestListRunsFailsClosedOnInvalidName is the falsification case for "skip
// what you do not recognize": an entry whose name is not a valid run id must
// fail the whole listing, never be dropped.
func TestListRunsFailsClosedOnInvalidName(t *testing.T) {
	t.Parallel()
	s, root := newTestStore(t, Options{})
	if err := s.CreateRun(testBackground, testRecord(t, testRunID)); err != nil {
		t.Fatalf("CreateRun = %v, want nil", err)
	}
	bad := filepath.Join(root, runsDirName, "run-UPPER")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatalf("MkdirAll(%q) = %v, want nil", bad, err)
	}

	_, err := s.ListRuns(testBackground)
	requireKind(t, err, domain.ErrorKindInvalidRunID)
}

// TestListRunsFailsClosedOnRegularFile: a plain file inside runs/ is not a
// run directory and must fail closed as infrastructure damage.
func TestListRunsFailsClosedOnRegularFile(t *testing.T) {
	t.Parallel()
	s, root := newTestStore(t, Options{})
	// The name is a valid run id on purpose: name validation must pass so the
	// failure comes from the entry not being a directory.
	stray := runDirOnDisk(root, "run-0009-zzzz")
	if err := os.WriteFile(stray, []byte("not a run"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) = %v, want nil", stray, err)
	}

	_, err := s.ListRuns(testBackground)
	requireKind(t, err, domain.ErrorKindStoreIOFailed)
}

// TestListRunsFailsClosedOnSymlinkedEntry: a symlinked run directory is a path
// escape attempt, rejected like every other symlink below the root — the link
// is never followed.
func TestListRunsFailsClosedOnSymlinkedEntry(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == goosWindows {
		// Creating a symlink on Windows needs SeCreateSymbolicLinkPrivilege,
		// which CI runners do not always grant; the symlinked-entry case is
		// covered on POSIX instead.
		return
	}
	s, root := newTestStore(t, Options{})
	if err := s.CreateRun(testBackground, testRecord(t, testRunID)); err != nil {
		t.Fatalf("CreateRun = %v, want nil", err)
	}
	inside := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatalf("MkdirAll(inside) = %v, want nil", err)
	}
	link := filepath.Join(root, runsDirName, "run-0002-efgh")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}

	_, err := s.ListRuns(testBackground)
	requireKind(t, err, domain.ErrorKindPathEscape)
}

// TestListRunsOnClosedStore: a stale handle must never reach the closed state
// root. (Also registered in the canonical closed-store table.)
func TestListRunsOnClosedStore(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t, Options{})
	if err := s.Close(testBackground); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	_, err := s.ListRuns(testBackground)
	requireKind(t, err, domain.ErrorKindStoreClosed)
}

// TestListRunsHonoursCancelledContext: a cancelled caller gets a classified
// CANCELLED, not a hang and not a raw context error.
func TestListRunsHonoursCancelledContext(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t, Options{})
	ctx, cancel := context.WithCancel(testBackground)
	cancel()

	_, err := s.ListRuns(ctx)
	requireKind(t, err, domain.ErrorKindCancelled)
}

// TestListRunsToleratesNilContext: a nil context degrades to Background, like
// every other public store method, instead of panicking.
func TestListRunsToleratesNilContext(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t, Options{})
	if err := s.CreateRun(testBackground, testRecord(t, testRunID)); err != nil {
		t.Fatalf("CreateRun = %v, want nil", err)
	}

	//nolint:staticcheck // deliberately passing a nil context to pin the tolerance
	ids, err := s.ListRuns(nil)
	if err != nil {
		t.Fatalf("ListRuns(nil) = %v, want nil", err)
	}
	if !slices.Equal(ids, []string{testRunID}) {
		t.Fatalf("ListRuns(nil) = %v, want [%s]", ids, testRunID)
	}
}
