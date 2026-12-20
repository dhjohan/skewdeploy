package run_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

var testBackground = context.Background()

const testRunID = "run-0001-abcd"

// Extra run ids for tests that need more than one run in a store.
const (
	testRunID2 = "run-0002-efgh"
	testRunID3 = "run-0003-cdef"
)

// Holder names for the two managers a test opens on one state root: the
// primary holder owns the run, the secondary is the other process that
// reclaims, reconciles, or races it.
const (
	testHolderPrimary   = "holder-1"
	testHolderSecondary = "holder-2"
)

// newTestManager opens a manager on a fresh state root with an injected,
// manually advanced clock shared by the manager and the store.
func newTestManager(t *testing.T, now *time.Time) (*run.Manager, string) {
	t.Helper()
	return newTestManagerWithOptions(t, now, run.Options{})
}

// newTestManagerWithOptions applies configure on top of the standard test
// defaults, so a test can inject a verifier without losing the clock or TTL.
func newTestManagerWithOptions(t *testing.T, now *time.Time, opts run.Options) (*run.Manager, string) {
	t.Helper()
	root := t.TempDir()
	opts.Now = func() time.Time { return *now }
	if opts.HolderID == "" {
		opts.HolderID = testHolderPrimary
	}
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = time.Hour
	}
	m, err := run.OpenManager(root, opts)
	if err != nil {
		t.Fatalf("OpenManager = %v, want nil", err)
	}
	t.Cleanup(func() {
		// Close the store, then remove the run tree explicitly before TempDir's
		// own RemoveAll walks it: on Windows a directory whose entries were just
		// unlinked can still read as non-empty while the OS unwinds the
		// asynchronous unlink. LIFO cleanup order runs this first.
		_ = m.CloseStore(testBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})
	return m, root
}

// openManagerOn opens another manager on an existing state root as the
// secondary holder, for tests that need a second process (reclaim,
// stale-generation fencing, racing callers).
func openManagerOn(t *testing.T, root string, now *time.Time, opts run.Options) *run.Manager {
	t.Helper()
	opts.Now = func() time.Time { return *now }
	opts.HolderID = testHolderSecondary
	if opts.LeaseTTL == 0 {
		opts.LeaseTTL = time.Hour
	}
	m, err := run.OpenManager(root, opts)
	if err != nil {
		t.Fatalf("OpenManager(%s) = %v, want nil", opts.HolderID, err)
	}
	t.Cleanup(func() { _ = m.CloseStore(testBackground) })
	return m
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

func TestFinishUsesTerminalRecordAfterStatusEvent(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	reason := "password=supersecret\x00 " + strings.Repeat("x", 1000)
	finished, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, reason)
	if err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}

	inspection, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect after Finish = %v, want nil", err)
	}
	if len(inspection.Events) != 4 {
		t.Fatalf("events = %+v, want created, acquired, and two status changes", inspection.Events)
	}
	wantTypes := []domain.RunEventType{
		domain.RunEventCreated,
		domain.RunEventLeaseAcquired,
		domain.RunEventStatusChanged,
		domain.RunEventStatusChanged,
	}
	for i, event := range inspection.Events {
		if event.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, event.Seq, i+1)
		}
		if event.Type != wantTypes[i] {
			t.Fatalf("events[%d].Type = %s, want %s", i, event.Type, wantTypes[i])
		}
		if !event.Redacted {
			t.Fatalf("events[%d].Redacted = false, want true", i)
		}
	}
	if got := inspection.Events[3].Detail; got != "RUNNING -> COMPLETED" {
		t.Fatalf("final event detail = %q, want %q", got, "RUNNING -> COMPLETED")
	}
	if finished.Lease != nil {
		t.Fatalf("finished lease = %+v, want nil", finished.Lease)
	}
	if finished.Terminal == nil {
		t.Fatal("finished terminal record is nil")
	}
	if finished.Terminal.Reconciled {
		t.Fatal("finished terminal record Reconciled = true, want false")
	}
	if strings.Contains(finished.Terminal.Reason, "supersecret") || strings.ContainsAny(finished.Terminal.Reason, "\x00\n") {
		t.Fatalf("terminal reason was not redacted: %q", finished.Terminal.Reason)
	}
	if len(finished.Terminal.Reason) > domain.MaxTerminalReasonLen {
		t.Fatalf("terminal reason = %d bytes, want at most %d", len(finished.Terminal.Reason), domain.MaxTerminalReasonLen)
	}
}

// TestFinishAcceptsMultiByteReasonAtTheBound falsifies the rune-vs-byte bound
// mismatch end to end. A reason that internal/redact bounds to
// MaxTerminalReasonLen multi-byte runes encodes to several times that many
// bytes. Before the domain bound was counted in runes, the terminal write
// rejected it as out of bounds and Finish failed, leaving the run RUNNING with
// no way to record its outcome. Here the reason is persisted and the run
// reaches its terminal status.
func TestFinishAcceptsMultiByteReasonAtTheBound(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	// 600 multi-byte runes: redact trims to MaxTerminalReasonLen runes, which
	// encode to far more bytes than the bound.
	reason := strings.Repeat("界", 600)
	finished, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, reason)
	if err != nil {
		t.Fatalf("Finish with a multi-byte reason = %v, want nil", err)
	}
	if finished.Terminal == nil {
		t.Fatal("finished terminal record is nil")
	}
	if got := utf8.RuneCountInString(finished.Terminal.Reason); got > domain.MaxTerminalReasonLen {
		t.Fatalf("terminal reason = %d runes, want at most %d", got, domain.MaxTerminalReasonLen)
	}
	if finished.Status != domain.RunStatusCompleted {
		t.Fatalf("status = %q, want COMPLETED", finished.Status)
	}
}

func TestCloseRunLeavesStoreOpen(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCompleted || closed.Lease != nil {
		t.Fatalf("closed = %+v, want COMPLETED with the lease released", closed)
	}

	inspection, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect after run Close = %v, want the store to remain open", err)
	}
	if inspection.Report.Status != domain.RunStatusCompleted {
		t.Fatalf("status after Close = %s, want COMPLETED", inspection.Report.Status)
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

// TestHeartbeatRefusesAForeignLease pins that a manager only renews its own
// lease. Heartbeat re-reads the durable record, so without the holder check a
// stale caller would hand back whichever generation it found — including a run
// another holder has reclaimed — silently renewing a foreign lease instead of
// learning it no longer owns the run.
func TestHeartbeatRefusesAForeignLease(t *testing.T) {
	now := testNow()
	m1, root := newTestManagerWithOptions(t, &now, run.Options{HolderID: testHolderPrimary})
	startTestRun(t, m1)
	m2 := openManagerOn(t, root, &now, run.Options{})

	// m2 does not own the lease; renewing it must be refused, not silently
	// renew the primary's lease.
	requireDomainKind(t, m2.Heartbeat(testBackground, testRunID), domain.ErrorKindLeaseNotOwned)

	// The primary holder can still renew its own lease.
	if err := m1.Heartbeat(testBackground, testRunID); err != nil {
		t.Fatalf("m1.Heartbeat = %v, want nil", err)
	}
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
		HolderID: testHolderSecondary,
		LeaseTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenManager(second) = %v, want nil", err)
	}
	t.Cleanup(func() {
		_ = m2.CloseStore(testBackground)
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})

	lease, repair, err := m2.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil (stale lock reclaimed, torn tail repaired)", err)
	}
	if repair.TruncatedBytes == 0 {
		t.Fatalf("repair = %+v, want the torn tail reported as dropped", repair)
	}
	if lease.Generation != 2 || lease.Holder != testHolderSecondary {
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
