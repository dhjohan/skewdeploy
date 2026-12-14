package run_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// lapsedLease advances the shared clock past the lease TTL, the condition
// under which a holder is considered crashed.
func lapsedLease(t *testing.T, now *time.Time) {
	t.Helper()
	*now = now.Add(2 * time.Hour)
}

// assertReconcileTerminal asserts the durable state after a successful
// reconcile: terminal ERROR, the reconciliation flag set, the lease released,
// and the audit events written in the durable order.
func assertReconcileTerminal(t *testing.T, insp run.Inspection) {
	t.Helper()
	if insp.Report.Status != domain.RunStatusError {
		t.Fatalf("status = %s, want ERROR", insp.Report.Status)
	}
	if insp.Report.Lease != nil {
		t.Fatalf("lease = %+v, want nil (the terminal write releases it)", insp.Report.Lease)
	}
	term := insp.Report.Terminal
	if term == nil {
		t.Fatal("terminal record missing after reconcile")
	}
	if term.Outcome != domain.RunOutcomeError {
		t.Fatalf("outcome = %q, want ERROR", term.Outcome)
	}
	if !term.Reconciled {
		t.Fatal("reconciled = false after Reconcile; the terminal record must state how the run ended")
	}
	if term.FinishedAt.IsZero() {
		t.Fatal("finishedAt is zero after reconcile")
	}
	if got := countEvents(insp.Events, domain.RunEventReconciled); got != 1 {
		t.Fatalf("RUN_RECONCILED events = %d, want exactly 1; got events %v", got, eventTypes(insp.Events))
	}
	want := []domain.RunEventType{
		domain.RunEventCreated,
		domain.RunEventLeaseAcquired,
		domain.RunEventStatusChanged,
		domain.RunEventLeaseReclaimed,
		domain.RunEventLeaseAcquired,
		domain.RunEventReconciled,
		domain.RunEventStatusChanged,
	}
	if got := eventTypes(insp.Events); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// kindOf extracts the domain classification from either boundary's error
// type: the manager returns *domain.RunError, the store returns
// *runstore.Error.
func kindOf(t *testing.T, err error) domain.ErrorKind {
	t.Helper()
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return runErr.Kind
	}
	var storeErr *runstore.Error
	if errors.As(err, &storeErr) {
		return storeErr.Kind
	}
	t.Fatalf("error type = %T (%v), want a classified *domain.RunError or *runstore.Error", err, err)
	return ""
}

// TestReconcileWritesTerminalErrorAfterCrash is the reconciliation contract:
// a lapsed lease is a crash, and the durable record says so.
func TestReconcileWritesTerminalErrorAfterCrash(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	lapsedLease(t, &now)

	closed, err := m.Reconcile(testBackground, testRunID, "worker process died")
	if err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	if closed.Terminal == nil {
		t.Fatal("Reconcile returned no terminal record")
	}
	if closed.Terminal.Reason != "worker process died" {
		t.Fatalf("reason = %q, want the redacted reason echoed back", closed.Terminal.Reason)
	}

	insp := inspectRun(t, m)
	assertReconcileTerminal(t, insp)
}

// TestReconcileRefusesALiveLease is the guard the review flagged: a caller
// that merely read the record presents a lease that passes the generation
// fence, so reconciliation must refuse on liveness alone — and the live
// holder must keep ownership afterwards.
func TestReconcileRefusesALiveLease(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m1, root := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate, HolderID: testHolderPrimary})
	startTestRun(t, m1)
	m2 := openManagerOn(t, root, &now, run.Options{})

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	loop := runLoop(t, m1, ctx)
	hs.awaitPark(t) // one renewal committed; holder-1's lease is live now

	_, err := m2.Reconcile(testBackground, testRunID, "reconcile attempt")
	requireDomainKind(t, err, domain.ErrorKindLeaseNotOwned)

	insp := inspectRun(t, m1)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after the refused reconcile", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventReconciled); got != 0 {
		t.Fatalf("RUN_RECONCILED events = %d, want 0", got)
	}

	// The live holder is unaffected: it can still renew on demand, then the
	// loop stops cleanly on cancel, and Close still works.
	if err := m1.Heartbeat(testBackground, testRunID); err != nil {
		t.Fatalf("Heartbeat after the refused reconcile = %v, want nil", err)
	}
	cancel()
	res := waitForLoop(t, loop)
	requireDomainKind(t, res.err, domain.ErrorKindCancelled)
	if _, err := m1.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "holder finished"); err != nil {
		t.Fatalf("Close after the refused reconcile = %v, want nil", err)
	}
}

// TestReconcileRefusesItsOwnLiveLease covers the case where the caller is the
// lease holder itself: ReclaimLease would hand the live lease back as an
// idempotent no-op, so the refusal must come from the manager-level guard.
func TestReconcileRefusesItsOwnLiveLease(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	_, err := m.Reconcile(testBackground, testRunID, "reconcile attempt")
	requireDomainKind(t, err, domain.ErrorKindLeaseNotOwned)

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after the refused reconcile", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventReconciled); got != 0 {
		t.Fatalf("RUN_RECONCILED events = %d, want 0", got)
	}
}

// TestReconcileIsIdempotentAgainstItsOwnWrite: a second reconcile is a
// terminal-write refusal, not a new outcome.
func TestReconcileIsIdempotentAgainstItsOwnWrite(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)
	lapsedLease(t, &now)

	if _, err := m.Reconcile(testBackground, testRunID, "crashed"); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	before := len(inspectRun(t, m).Events)

	_, err := m.Reconcile(testBackground, testRunID, "again")
	requireDomainKind(t, err, domain.ErrorKindTerminalImmutable)
	if after := len(inspectRun(t, m).Events); after != before {
		t.Fatalf("events = %d, want %d (a second reconcile must write nothing)", after, before)
	}
}

// TestReconcileRefusesAnUnstartedRun: a CREATED run never crashed, and the
// transition table has no CREATED -> ERROR edge for it to take.
func TestReconcileRefusesAnUnstartedRun(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	before := len(inspectRun(t, m).Events)

	_, err := m.Reconcile(testBackground, testRunID, "no crash to reconcile")
	requireDomainKind(t, err, domain.ErrorKindInvalidTransition)
	if after := len(inspectRun(t, m).Events); after != before {
		t.Fatalf("events = %d, want %d (an unstarted run is untouched)", after, before)
	}
}

// TestReconcileCancellingRun exercises the other legal edge into ERROR: a run
// that was on its way to being cancelled when its holder died is reconciled
// through CANCELLING -> ERROR, and the audit trail records that transition.
func TestReconcileCancellingRun(t *testing.T) {
	now := testNow()
	m, root := newTestManager(t, &now)
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)

	rec, err := peer.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	rec.Status = domain.RunStatusCancelling
	rec.UpdatedAt = now
	if err := peer.WriteRecord(testBackground, testRunID, lease, rec); err != nil {
		t.Fatalf("WriteRecord(CANCELLING) = %v, want nil", err)
	}
	lapsedLease(t, &now)

	if _, err := m.Reconcile(testBackground, testRunID, "worker died mid-cancel"); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	insp := inspectRun(t, m)
	assertReconcileTerminal(t, insp)
	for _, e := range insp.Events {
		if e.Type == domain.RunEventStatusChanged && strings.Contains(e.Detail, "CANCELLING -> ERROR") {
			return
		}
	}
	t.Fatalf("no CANCELLING -> ERROR transition event in %v", eventTypes(insp.Events))
}

// TestReconcileDoesNotSweepResources: reconciliation is a terminal outcome,
// not a resource path. A leftover resource stays visible as an unremoved
// entry; the operator runs Close to clean up after the ERROR record exists.
func TestReconcileDoesNotSweepResources(t *testing.T) {
	now := testNow()
	m, root := newTestManager(t, &now)
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	lapsedLease(t, &now)

	if _, err := m.Reconcile(testBackground, testRunID, "worker process died"); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}

	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, closeKeyA)
	if res.RemovedAt != nil || res.VerifiedRemoved {
		t.Fatalf("resource = %+v, want it untouched by reconciliation", res)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceRemove); got != 0 {
		t.Fatalf("LEDGER_RESOURCE_REMOVED events = %d, want 0 (reconciliation never sweeps)", got)
	}
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("LEDGER_RESOURCE_CLOSE_FAILED events = %d, want 0", got)
	}
}

// TestReconcileRedactsReason: the reason is untrusted text, so it is redacted
// and bounded both in the terminal record and in the audit events.
func TestReconcileRedactsReason(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)
	lapsedLease(t, &now)

	reason := "worker died token=hunter2\nwhile holding " + strings.Repeat("y", 2000)
	closed, err := m.Reconcile(testBackground, testRunID, reason)
	if err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	if closed.Terminal == nil {
		t.Fatal("Reconcile returned no terminal record")
	}
	got := closed.Terminal.Reason
	if strings.Contains(got, "hunter2") {
		t.Fatalf("reason kept a credential-shaped value: %q", got)
	}
	if strings.ContainsAny(got, "\n\x00") {
		t.Fatalf("reason kept control characters: %q", got)
	}
	if len(got) > domain.MaxTerminalReasonLen {
		t.Fatalf("reason = %d bytes, want at most %d", len(got), domain.MaxTerminalReasonLen)
	}
	events := inspectRun(t, m).Events
	for _, e := range events {
		if strings.Contains(e.Detail, "hunter2") || strings.Contains(e.Detail, "token=") {
			t.Fatalf("event %q detail leaked the caller's text: %q", e.Type, e.Detail)
		}
	}
}

// TestReconcileRefusesARunReclaimedByAnotherHolder: once someone reclaims the
// lapsed lease and holds it live, a third party must not be able to
// reconcile the run out from under them.
func TestReconcileRefusesARunReclaimedByAnotherHolder(t *testing.T) {
	now := testNow()
	m1, root := newTestManagerWithOptions(t, &now, run.Options{HolderID: testHolderPrimary})
	startTestRun(t, m1)
	other := openManagerOn(t, root, &now, run.Options{})
	lapsedLease(t, &now)

	reclaimed, _, err := other.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	if reclaimed.Generation != 2 {
		t.Fatalf("reclaimed generation = %d, want 2", reclaimed.Generation)
	}

	_, err = m1.Reconcile(testBackground, testRunID, "holder went quiet")
	requireDomainKind(t, err, domain.ErrorKindLeaseNotOwned)
	insp := inspectRun(t, m1)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after the refused reconcile", insp.Report.Status)
	}

	// The reclaiming holder keeps a working lease: it can still close the run.
	if _, err := other.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "holder finished"); err != nil {
		t.Fatalf("Close after the refused reconcile = %v, want nil", err)
	}
}

// TestReconcileOfConcurrentCallers: two managers racing to reconcile must
// produce exactly one terminal reconciliation. The loser's exact error kind
// depends on which stage it loses at (preflight liveness, reclaim, or the
// terminal check), so the assertions pin the invariants, not the scheduling:
// exactly one success, one classified loser error, one RUN_RECONCILED event,
// and a terminal ERROR record with the reconciliation flag set.
func TestReconcileOfConcurrentCallers(t *testing.T) {
	now := testNow()
	m1, root := newTestManagerWithOptions(t, &now, run.Options{HolderID: testHolderPrimary})
	startTestRun(t, m1)
	m2 := openManagerOn(t, root, &now, run.Options{})
	lapsedLease(t, &now)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, mgr := range []*run.Manager{m1, m2} {
		wg.Add(1)
		go func(mgr *run.Manager) {
			defer wg.Done()
			_, err := mgr.Reconcile(testBackground, testRunID, "crashed")
			results <- err
		}(mgr)
	}
	wg.Wait()
	close(results)

	var nils int
	for err := range results {
		if err == nil {
			nils++
			continue
		}
		if kindOf(t, err) == "" {
			t.Fatalf("loser error is unclassified: %T (%v)", err, err)
		}
	}
	if nils != 1 {
		t.Fatalf("successful reconciles = %d, want exactly 1", nils)
	}
	insp := inspectRun(t, m1)
	if got := countEvents(insp.Events, domain.RunEventReconciled); got != 1 {
		t.Fatalf("RUN_RECONCILED events = %d, want exactly 1", got)
	}
	// The exact event order is asserted in the sequential tests; here only the
	// invariants hold, because a racing reclaim may append its own audit lines.
	if insp.Report.Status != domain.RunStatusError || insp.Report.Terminal == nil || !insp.Report.Terminal.Reconciled {
		t.Fatalf("report = %+v, want terminal ERROR with Reconciled = true", insp.Report)
	}
}

// TestReconcileAfterStoreClosed: the store gate is checked before anything
// else, so a closed store refuses with STORE_CLOSED.
func TestReconcileAfterStoreClosed(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)
	if err := m.CloseStore(testBackground); err != nil {
		t.Fatalf("CloseStore = %v, want nil", err)
	}
	_, err := m.Reconcile(testBackground, testRunID, "crashed")
	requireRunstoreKind(t, err, domain.ErrorKindStoreClosed)
}
