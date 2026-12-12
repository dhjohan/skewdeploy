package runstore

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// testBackground is the ambient context for store tests. Context handling
// is asserted explicitly by the mutator and cancellation tests; every other
// call site is not interested in it.
var testBackground = context.Background()

const testRunID = "run-0001-abcd"

// testHolder is the lease holder identity shared by the store tests.
const testHolder = "holder-1"

// newTestStore opens a Store on a fresh temporary state root.
func newTestStore(t *testing.T, opts Options) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := Open(root, opts)
	if err != nil {
		t.Fatalf("Open(%q) = %v, want nil", root, err)
	}
	// Cleanup runs in LIFO order, so this closes the store and removes the
	// run-state tree before t.TempDir's own RemoveAll walks the same tree.
	// On Windows a directory whose entries were just unlinked can still be
	// reported as non-empty while the OS unwinds the asynchronous unlink, so
	// leaving the removal to TempDir would make tests intermittently fail on
	// this platform for reasons unrelated to the store. No sleeps are used.
	t.Cleanup(func() {
		_ = s.Close(testBackground)
		_ = os.RemoveAll(filepath.Join(root, runsDirName))
	})
	return s, root
}

func testTime() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }

func testRecord(t *testing.T, runID string) domain.RunRecord {
	t.Helper()
	rec, err := domain.NewRunRecord(runID, testTime())
	if err != nil {
		t.Fatalf("NewRunRecord(%q) = %v, want nil", runID, err)
	}
	return rec
}

// acquireTestLease installs a lease for the test run through the real
// acquire path, with a deterministic clock so lease timestamps and record
// validation are reproducible. Tests that exercise fencing or expiry set
// their own clock instead of using this helper.
func acquireTestLease(t *testing.T, s *Store, id string) *domain.Lease {
	t.Helper()
	s.now = testTime
	lease, err := s.AcquireLease(testBackground, id, testHolder, time.Hour)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	return lease
}

// runningRecord returns a valid CREATED -> RUNNING transition of rec.
func runningRecord(rec domain.RunRecord) domain.RunRecord {
	out := rec
	out.Status = domain.RunStatusRunning
	out.UpdatedAt = rec.CreatedAt.Add(time.Minute)
	out.Lease = &domain.Lease{
		Holder:          testHolder,
		AcquiredAt:      rec.CreatedAt,
		LastHeartbeatAt: rec.CreatedAt.Add(time.Minute),
		ExpiresAt:       rec.CreatedAt.Add(time.Hour),
		Generation:      1,
	}
	return out
}

func testEvent(seq uint64) domain.RunEvent {
	return domain.RunEvent{
		Seq:      seq,
		TS:       testTime(),
		Type:     domain.RunEventLeaseHeartbeat,
		Detail:   "heartbeat ok",
		Redacted: true,
	}
}

// requireKind asserts that err is a *Error carrying the wanted domain kind.
func requireKind(t *testing.T, err error, want domain.ErrorKind) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want kind %q", want)
	}
	var storeErr *Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err type = %T, want *Error (err=%v)", err, err)
	}
	if storeErr.Kind != want {
		t.Fatalf("kind = %q, want %q (err=%v)", storeErr.Kind, want, err)
	}
}

// secondResourceKey is the second distinct ledger key shared by the fencing
// and resource tests, for the entry that is added after the seeded one.
const secondResourceKey = "volume:fedcba9876543210"

// testResourceKind is the resource kind the shared ledger fixtures use.
const testResourceKind = "volume"

// testLedgerResource returns one valid resource entry. The key charset is the
// domain's ledger charset, so it passes ValidateLedgerResource unchanged.
func testLedgerResource(t *testing.T) domain.LedgerResource {
	t.Helper()
	return domain.LedgerResource{
		Key:       "volume:0123456789abcdef",
		Kind:      testResourceKind,
		CreatedAt: testTime(),
	}
}

// seedRunRecord creates the run record for tests that assert ledger, append,
// or lock behaviour rather than creation behaviour. Tests that pin the
// record-before-events guard deliberately do not call this.
func seedRunRecord(t *testing.T, s *Store) {
	t.Helper()
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
}

// runDirOnDisk returns the on-disk path of one run directory for tests that
// need to plant raw fixtures.
func runDirOnDisk(root, id string) string { return filepath.Join(root, runsDirName, id) }

// readRunFile reads one file inside the test run directory through the
// store's os.Root, avoiding host-path file reads in tests.
func readRunFile(t *testing.T, s *Store, name string) []byte {
	t.Helper()
	data, err := s.root.ReadFile(path.Join(runsDirName, testRunID, name))
	if err != nil {
		t.Fatalf("root.ReadFile(%q) = %v, want nil", name, err)
	}
	return data
}

// requireNoTempFiles asserts that no atomic-write temp file was left behind.
func requireNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) = %v, want nil", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempFilePrefix) {
			t.Fatalf("leftover temp file %q in run directory", e.Name())
		}
	}
}
