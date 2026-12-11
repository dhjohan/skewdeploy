package run_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

var testBackground = context.Background()

const testRunID = "run-0001-abcd"

// newTestManager opens a manager on a fresh state root with an injected,
// manually advanced clock shared by the manager and the store.
func newTestManager(t *testing.T, now *time.Time) (*run.Manager, string) {
	t.Helper()
	root := t.TempDir()
	m, err := run.OpenManager(root, run.Options{
		Now:      func() time.Time { return *now },
		HolderID: "holder-1",
		LeaseTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenManager = %v, want nil", err)
	}
	t.Cleanup(func() {
		// Close, then remove the run tree explicitly before TempDir's own
		// RemoveAll walks it: on Windows a directory whose entries were just
		// unlinked can still read as non-empty while the OS unwinds the
		// asynchronous unlink. LIFO cleanup order runs this first.
		_ = m.Close(testBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})
	return m, root
}

func testNow() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }

func requireRunstoreKind(t *testing.T, err error, want domain.ErrorKind) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want kind %q", want)
	}
	var storeErr *runstore.Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err type = %T, want *runstore.Error (err=%v)", err, err)
	}
	if storeErr.Kind != want {
		t.Fatalf("kind = %q, want %q (err=%v)", storeErr.Kind, want, err)
	}
}

func TestCreateStartFinishLifecycle(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)

	rec, err := m.Create(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if rec.Status != domain.RunStatusCreated {
		t.Fatalf("status = %s, want CREATED", rec.Status)
	}

	started, err := m.Start(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	if started.Status != domain.RunStatusRunning || started.Lease == nil || started.Lease.Generation != 1 {
		t.Fatalf("started = %+v, want RUNNING with a generation 1 lease", started)
	}

	insp, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if insp.LeaseState != run.LeaseStateActive {
		t.Fatalf("leaseState = %s, want ACTIVE", insp.LeaseState)
	}
	if len(insp.Events) != 3 {
		t.Fatalf("events = %+v, want created, acquired, status-changed", insp.Events)
	}
	for i, e := range insp.Events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d (contiguous audit trail)", i, e.Seq, i+1)
		}
	}

	finished, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}
	if finished.Status != domain.RunStatusCompleted || finished.Lease != nil {
		t.Fatalf("finished = %+v, want COMPLETED with the lease released", finished)
	}
	if finished.Terminal == nil || finished.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("terminal = %+v, want the COMPLETED outcome", finished.Terminal)
	}

	insp, err = m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect after Finish = %v, want nil", err)
	}
	if insp.LeaseState != run.LeaseStateNone {
		t.Fatalf("leaseState = %s, want NONE after the terminal write", insp.LeaseState)
	}
	if len(insp.Events) != 4 {
		t.Fatalf("events = %+v, want the status change recorded before the terminal write", insp.Events)
	}
	if insp.Events[3].Type != domain.RunEventStatusChanged {
		t.Fatalf("last event type = %s, want STATUS_CHANGED", insp.Events[3].Type)
	}
}

func TestCreateDuplicateIsRunExists(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	_, err := m.Create(testBackground, testRunID)
	requireRunstoreKind(t, err, domain.ErrorKindRunExists)
}

func TestStartWithoutCreateIsRecordNotFound(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	_, err := m.Start(testBackground, testRunID)
	requireRunstoreKind(t, err, domain.ErrorKindRecordNotFound)
}

func TestFinishFromCreatedIsInvalidTransition(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	_, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, "too early")
	if err == nil {
		t.Fatal("Finish from CREATED succeeded, want INVALID_TRANSITION")
	}
	var runErr *domain.RunError
	if !errors.As(err, &runErr) || runErr.Kind != domain.ErrorKindInvalidTransition {
		t.Fatalf("err = %v, want INVALID_TRANSITION", err)
	}
}

func TestInspectReportsLeaseStates(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	insp, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if insp.LeaseState != run.LeaseStateNone {
		t.Fatalf("leaseState before Start = %s, want NONE", insp.LeaseState)
	}

	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	insp, err = m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if insp.LeaseState != run.LeaseStateActive {
		t.Fatalf("leaseState after Start = %s, want ACTIVE", insp.LeaseState)
	}

	// The holder crashes: time moves past its lease. The run must stay
	// inspectable, and it must read as expired rather than owned.
	now = now.Add(2 * time.Hour)
	insp, err = m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect after the lease lapsed = %v, want nil (a crashed run is inspectable)", err)
	}
	if insp.LeaseState != run.LeaseStateExpired {
		t.Fatalf("leaseState = %s, want EXPIRED", insp.LeaseState)
	}
}

func TestHeartbeatRenewsAndThenExpires(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	now = now.Add(30 * time.Minute)
	if err := m.Heartbeat(testBackground, testRunID); err != nil {
		t.Fatalf("Heartbeat = %v, want nil", err)
	}
	insp, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if !insp.Report.Lease.LastHeartbeatAt.Equal(now) {
		t.Fatalf("lastHeartbeatAt = %v, want %v", insp.Report.Lease.LastHeartbeatAt, now)
	}

	now = now.Add(2 * time.Hour)
	requireRunstoreKind(t, m.Heartbeat(testBackground, testRunID), domain.ErrorKindLeaseExpired)
}

func TestHeartbeatUnleasedRunIsClassified(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	// CREATED has no lease: renewing must be a classified failure, never a
	// nil dereference.
	requireRunstoreKind(t, m.Heartbeat(testBackground, testRunID), domain.ErrorKindLeaseNotOwned)
}

// TestCrashRecoveryEndToEnd is the M1 recovery story in one flow: a holder
// crashes mid-append, the run stays inspectable, a new holder reclaims the
// next generation, the torn tail is repaired, and work resumes.
func TestCrashRecoveryEndToEnd(t *testing.T) {
	now := testNow()
	m, root := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	// The crash: the lock directory is left behind and the last ledger line
	// was only half written.
	dir := filepath.Join(root, "runs", testRunID)
	if err := os.Mkdir(filepath.Join(dir, "lock"), 0o700); err != nil {
		t.Fatalf("Mkdir(lock) = %v, want nil", err)
	}
	ledger, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // test-only: the ledger is inside this test's own t.TempDir
	if err != nil {
		t.Fatalf("OpenFile = %v, want nil", err)
	}
	if _, err := ledger.WriteString(`{"seq":99,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT"`); err != nil {
		t.Fatalf("WriteString torn tail = %v, want nil", err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	now = now.Add(2 * time.Hour)

	// The torn tail fails closed on reads even though the lock directory is
	// stale: inspectability never means quietly dropping the torn bytes, so
	// recovery has to be explicit.
	_, err = m.Inspect(testBackground, testRunID)
	requireRunstoreKind(t, err, domain.ErrorKindInvalidRecord)

	m2, err := run.OpenManager(root, run.Options{
		Now:      func() time.Time { return now },
		HolderID: "holder-2",
		LeaseTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenManager(second) = %v, want nil", err)
	}
	t.Cleanup(func() {
		_ = m2.Close(testBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})

	lease, repair, err := m2.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil (stale lock reclaimed, torn tail repaired)", err)
	}
	if repair.TruncatedBytes == 0 {
		t.Fatalf("repair = %+v, want the torn tail reported as dropped", repair)
	}
	if lease.Generation != 2 || lease.Holder != "holder-2" {
		t.Fatalf("lease = %+v, want generation 2 holder-2", lease)
	}
	insp, err := m2.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect after Reclaim = %v, want nil (the ledger is repaired)", err)
	}
	if insp.LeaseState != run.LeaseStateActive {
		t.Fatalf("leaseState = %s, want ACTIVE under the new holder", insp.LeaseState)
	}
	for i, e := range insp.Events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d after repair, want %d", i, e.Seq, i+1)
		}
	}
	if err := m2.Heartbeat(testBackground, testRunID); err != nil {
		t.Fatalf("Heartbeat after Reclaim = %v, want nil (work resumes)", err)
	}
}

func TestFinishRedactsAndBoundsReason(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	reason := "cleanup failed\nwith a control char\x00 and a very long tail " + strings.Repeat("x", 5000)
	finished, err := m.Finish(testBackground, testRunID, domain.RunOutcomeFailed, reason)
	if err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}
	got := finished.Terminal.Reason
	if strings.ContainsAny(got, "\n\x00") {
		t.Fatalf("terminal reason kept control characters: %q", got)
	}
	if len(got) > domain.MaxTerminalReasonLen {
		t.Fatalf("terminal reason = %d bytes, want at most %d", len(got), domain.MaxTerminalReasonLen)
	}
}

func TestDefaultHolderIDIsValid(t *testing.T) {
	holder := run.DefaultHolderID()
	if holder == "" {
		t.Fatal("DefaultHolderID returned an empty holder")
	}
	if len(holder) > domain.MaxLeaseHolderLen {
		t.Fatalf("holder = %q (%d bytes), want at most %d", holder, len(holder), domain.MaxLeaseHolderLen)
	}
	if strings.HasPrefix(holder, "-") || strings.HasSuffix(holder, "-") {
		t.Fatalf("holder = %q, want no leading or trailing hyphen", holder)
	}
	for _, r := range holder {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-':
		default:
			t.Fatalf("holder = %q contains an unsupported character %q", holder, r)
		}
	}
}
