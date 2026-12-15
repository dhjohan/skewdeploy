package runstore_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// externalResourceKind is the resource kind the external package fixtures use,
// declared here because the internal package's constant is not visible here.
const externalResourceKind = "volume"

// TestPublicErrorsAreClassifiedAndLabelled is the architectural guard for the
// store's error surface. Every public operation must fail with the store's
// own classified error type, never a raw filesystem error, and the operation
// label must be the operation the caller actually invoked — a shared helper
// must never relabel it as its own.
func TestPublicErrorsAreClassifiedAndLabelled(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	s, err := runstore.Open(root, runstore.Options{})
	if err != nil {
		t.Fatalf("Open = %v, want nil", err)
	}
	// Match newTestStore's Windows cleanup: close first, then remove the run
	// tree before t.TempDir's own RemoveAll walks it. A directory whose
	// entries were just unlinked can still read as non-empty while the OS
	// unwinds the asynchronous unlink. No sleeps are used.
	t.Cleanup(func() {
		_ = s.Close(externalBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})

	const missingRun = "run-9999-zzzz"
	cases := map[string]struct {
		op   string
		call func() error
	}{
		"create-run": {
			op:   "runstore create-run",
			call: func() error { return s.CreateRun(externalBackground, domain.RunRecord{}) },
		},
		"write-record": {
			op:   "runstore write-record",
			call: func() error { return s.WriteRecord(externalBackground, missingRun, nil, domain.RunRecord{}) },
		},
		"read-record": {
			op: "runstore read-record",
			call: func() error {
				_, err := s.ReadRecord(externalBackground, missingRun)
				return err
			},
		},
		// This case is the regression guard for the op label: AppendEvent
		// reads the record through a shared helper, and the error must still
		// be labelled append-event, not read-record.
		"append-event": {
			op:   "runstore append-event",
			call: func() error { return s.AppendEvent(externalBackground, missingRun, nil, domain.RunEvent{}) },
		},
		"read-events": {
			op: "runstore read-events",
			call: func() error {
				_, err := s.ReadEvents(externalBackground, missingRun)
				return err
			},
		},
		"mutate": {
			op: "runstore mutate",
			call: func() error {
				return s.Mutate(externalBackground, "../escape", nil, func(tx *runstore.RunTx) error { return nil })
			},
		},
		"with-lock": {
			op: "runstore lock",
			call: func() error {
				lock, err := s.WithLock(externalBackground, "../escape")
				if err != nil {
					return err
				}
				return lock.Unlock()
			},
		},
		"repair-ledger": {
			op: "runstore repair-ledger",
			call: func() error {
				_, err := s.RepairLedger(externalBackground, missingRun, nil)
				return err
			},
		},
		"acquire-lease": {
			op: "runstore acquire-lease",
			call: func() error {
				_, err := s.AcquireLease(externalBackground, missingRun, "holder-1", time.Hour)
				return err
			},
		},
		// ReclaimLease labels its failures with the acquire-family operation,
		// because it installs the next generation through that path.
		"reclaim-lease": {
			op: "runstore acquire-lease",
			call: func() error {
				_, _, err := s.ReclaimLease(externalBackground, missingRun, "holder-1", time.Hour)
				return err
			},
		},
		"heartbeat": {
			op:   "runstore heartbeat",
			call: func() error { return s.Heartbeat(externalBackground, missingRun, nil, time.Hour) },
		},
		"release-lease": {
			op:   "runstore release-lease",
			call: func() error { return s.ReleaseLease(externalBackground, missingRun, nil) },
		},
		"add-resource": {
			op: "runstore add-resource",
			call: func() error {
				return s.AddResource(externalBackground, missingRun, nil, domain.LedgerResource{
					Key:       "volume:0123456789abcdef",
					Kind:      "volume",
					CreatedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
				})
			},
		},
		"remove-resource": {
			op: "runstore remove-resource",
			call: func() error {
				return s.RemoveResource(externalBackground, missingRun, nil,
					"volume:0123456789abcdef",
					time.Date(2026, 12, 10, 12, 1, 0, 0, time.UTC), true, nil)
			},
		},
		"read-resources": {
			op: "runstore read-resources",
			call: func() error {
				_, err := s.ReadResources(externalBackground, missingRun)
				return err
			},
		},
		"list-runs": {
			op: "runstore list-runs",
			call: func() error {
				// "runs" is the durable layout name below the state root
				// (unexported in the package, so spelled out here). Planting
				// an entry that is not a valid run id must fail closed with
				// the caller's operation label, not skip the entry.
				bad := filepath.Join(root, "runs", "run-UPPER")
				if err := os.MkdirAll(bad, 0o700); err != nil {
					t.Fatalf("MkdirAll(%q) = %v, want nil", bad, err)
				}
				_, err := s.ListRuns(externalBackground)
				return err
			},
		},
	}

	for name, tc := range cases {
		err := tc.call()
		if err == nil {
			t.Fatalf("%s succeeded, want a classified failure", name)
		}
		var storeErr *runstore.Error
		if !errors.As(err, &storeErr) {
			t.Fatalf("%s returned %T (%v), want *runstore.Error (an unclassified error leaks the filesystem)", name, err, err)
		}
		if storeErr.Kind == "" {
			t.Fatalf("%s returned an error with no domain kind: %+v", name, storeErr)
		}
		if storeErr.Op != tc.op {
			t.Fatalf("%s error op = %q, want %q (a shared helper relabelled the caller's operation)", name, storeErr.Op, tc.op)
		}
		if storeErr.Error() == "" {
			t.Fatalf("%s rendered an empty message, which reads as success", name)
		}
		if len(storeErr.Error()) > 512 {
			t.Fatalf("%s rendered an unbounded message (%d bytes)", name, len(storeErr.Error()))
		}
	}
}

// TestLateStageFailuresKeepTheCallerOperationLabel is the falsification case
// for the op-label contract at the composition seam. The table above fails
// each operation before any durable write, so it cannot see the harder
// failure: an operation that composes a second write through a shared helper
// and is relabelled by it. A torn event ledger makes the ledger-state read
// inside a resource write fail after the set write has landed, and the failure
// must still carry the operation the caller invoked, not append-event.
//
// This test is the regression guard for the defect class #12 was opened for:
// PR #16's resource path delegated to appendLocked, which labelled its record
// read and lease fence with its own op. The helper now takes the caller's op.
func TestLateStageFailuresKeepTheCallerOperationLabel(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	s, err := runstore.Open(root, runstore.Options{})
	if err != nil {
		t.Fatalf("Open = %v, want nil", err)
	}
	// Match newTestStore's Windows cleanup: close first, then remove the run
	// tree before t.TempDir's own RemoveAll walks it. A directory whose
	// entries were just unlinked can still read as non-empty while the OS
	// unwinds the asynchronous unlink. No sleeps are used.
	t.Cleanup(func() {
		_ = s.Close(externalBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})

	const lateRun = "run-0007-wxyz"
	resourceTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	created, err := domain.NewRunRecord(lateRun, resourceTime)
	if err != nil {
		t.Fatalf("NewRunRecord = %v, want nil", err)
	}
	if err := s.CreateRun(externalBackground, created); err != nil {
		t.Fatalf("CreateRun = %v, want nil", err)
	}
	lease, err := s.AcquireLease(externalBackground, lateRun, "holder-1", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	if err := s.AddResource(externalBackground, lateRun, lease, domain.LedgerResource{
		Key: "volume:0123456789abcdef", Kind: externalResourceKind, CreatedAt: resourceTime,
	}); err != nil {
		t.Fatalf("seed AddResource = %v, want nil", err)
	}

	// Tear the final ledger line: the resource writes below land their set
	// write first and then fail inside the event chain, which is the only way
	// to reach the mislabel from the public API.
	torn := filepath.Join(root, "runs", lateRun, "events.jsonl")
	if err := os.WriteFile(torn, []byte("{\"seq\":1,\"ts\":\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(torn ledger) = %v, want nil", err)
	}

	requireLabelled(t, s.AddResource(externalBackground, lateRun, lease, domain.LedgerResource{
		Key: "volume:fedcba9876543210", Kind: externalResourceKind, CreatedAt: resourceTime,
	}), "runstore add-resource")
	requireLabelled(t, s.RemoveResource(externalBackground, lateRun, lease,
		"volume:0123456789abcdef", resourceTime.Add(time.Minute), true, nil),
		"runstore remove-resource")
	// A read against the same torn ledger keeps its own label too: the ledger
	// parse helpers are shared with the append path.
	requireLabelled(t, func() error {
		_, rerr := s.ReadEvents(externalBackground, lateRun)
		return rerr
	}(), "runstore read-events")
}

// requireLabelled asserts that err is a classified *runstore.Error carrying
// the wanted operation label.
func requireLabelled(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want a labelled failure for %s", want)
	}
	var storeErr *runstore.Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err = %T (%v), want *runstore.Error", err, err)
	}
	if storeErr.Op != want {
		t.Fatalf("op = %q, want %q (a shared helper relabelled the caller's operation)", storeErr.Op, want)
	}
}
