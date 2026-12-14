package run_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// gateGrace bounds waiting for the loop in the tests. Every handshake here is
// normally instantaneous; the bound exists so a broken fixture fails the test
// instead of hanging the suite, and no assertion depends on how long it takes.
const gateGrace = 10 * time.Second

// handshake is the deterministic seam for Run's timing. The loop announces a
// park ("I am between renewals, nothing in flight") and then waits for the
// test to let the next renewal through. Because a park is only announced once
// the previous renewal is complete and no renewal has started, the test can
// put the run into any state and be sure the renewal it then releases observes
// exactly that state.
type handshake struct {
	parked  chan struct{}
	release chan struct{}
	waits   atomic.Int32
}

func newHandshake() *handshake {
	return &handshake{parked: make(chan struct{}), release: make(chan struct{})}
}

// gate is the Options.HeartbeatGate value. It reports "the loop is parked,
// nothing in flight" and then waits for the test's go-ahead, so the renewal it
// unblocks runs only after everything the test did while it was parked.
func (h *handshake) gate(ctx context.Context) error {
	h.waits.Add(1)
	select {
	case h.parked <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-h.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// awaitPark waits until the loop has parked. At that point every renewal the
// loop has counted is durable and the loop is not inside the store.
func (h *handshake) awaitPark(t *testing.T) {
	t.Helper()
	select {
	case <-h.parked:
	case <-time.After(gateGrace):
		t.Fatal("heartbeat loop never parked")
	}
}

// releaseRenewal lets a parked loop take its next renewal.
func (h *handshake) releaseRenewal(t *testing.T) {
	t.Helper()
	select {
	case h.release <- struct{}{}:
	case <-time.After(gateGrace):
		t.Fatal("heartbeat loop never took the released renewal")
	}
}

// refusedWithoutParking reports Run's answer to a request it must refuse
// before its first renewal. A refusal exits promptly; a loop that parks instead
// of refusing fails here immediately rather than after the grace bound, so a
// regressed preflight costs milliseconds to detect.
func refusedWithoutParking(t *testing.T, hs *handshake, out <-chan runResult) (runResult, bool) {
	t.Helper()
	select {
	case <-hs.parked:
		return runResult{}, false
	case res := <-out:
		return res, true
	case <-time.After(gateGrace):
		t.Fatal("the loop neither exited nor parked for the refused request")
		return runResult{}, false
	}
}

type runResult struct {
	summary run.RunSummary
	err     error
}

// runLoop starts m.Run in the background and returns its result.
func runLoop(t *testing.T, m *run.Manager, ctx context.Context) <-chan runResult {
	t.Helper()
	out := make(chan runResult, 1)
	go func() {
		summary, err := m.Run(ctx, testRunID)
		out <- runResult{summary: summary, err: err}
	}()
	return out
}

// waitForLoop waits for a background loop to exit, failing the test rather than
// hanging when a broken fixture leaves it running.
func waitForLoop(t *testing.T, out <-chan runResult) runResult {
	t.Helper()
	select {
	case res := <-out:
		return res
	case <-time.After(gateGrace):
		t.Fatal("heartbeat loop did not exit within the grace bound")
		return runResult{}
	}
}

// countHeartbeats counts the loop's durable renewals through a manager.
func countHeartbeats(t *testing.T, m *run.Manager) int {
	t.Helper()
	return countEvents(inspectRun(t, m).Events, domain.RunEventLeaseHeartbeat)
}

// countPeerHeartbeats counts them through a peer store on the same state root,
// which keeps reading after the manager's own store has been closed.
func countPeerHeartbeats(t *testing.T, peer *runstore.Store) int {
	t.Helper()
	events, err := peer.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	return countEvents(events, domain.RunEventLeaseHeartbeat)
}

// TestRunRenewsUntilContextCancelled is the loop's core contract: one renewal
// immediately, then exactly one per released interval, every one durable, and
// the caller's cancellation classified rather than swallowed.
func TestRunRenewsUntilContextCancelled(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	out := runLoop(t, m, ctx)

	const renewals = 3
	for i := 0; i < renewals; i++ {
		hs.awaitPark(t)
		hs.releaseRenewal(t)
	}
	hs.awaitPark(t)
	cancel()

	res := waitForLoop(t, out)
	requireDomainKind(t, res.err, domain.ErrorKindCancelled)
	if res.summary.Renewals != renewals+1 {
		t.Fatalf("renewals = %d, want %d (one immediately, then one per release)", res.summary.Renewals, renewals+1)
	}
	if durables := countHeartbeats(t, m); durables != renewals+1 {
		t.Fatalf("durable heartbeat events = %d, want %d", durables, renewals+1)
	}
	if hs.waits.Load() != renewals+1 {
		t.Fatalf("gate calls = %d, want %d (one per renewal)", hs.waits.Load(), renewals+1)
	}
}

// TestRunClassifiesDeadlineExceeded proves a caller deadline is reported as
// TIMEOUT through the store's own classification rather than as a generic
// failure, and that the loop renews nothing.
func TestRunClassifiesDeadlineExceeded(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	before := countHeartbeats(t, m)

	ctx, cancel := context.WithTimeout(testBackground, 0)
	defer cancel()
	<-ctx.Done() // deterministically expired, with no sleeping in this test

	res, ok := refusedWithoutParking(t, hs, runLoop(t, m, ctx))
	if !ok {
		t.Fatal("the loop parked for an expired deadline: its first read must fail first")
	}
	requireRunstoreKind(t, res.err, domain.ErrorKindTimeout)
	if res.summary.Renewals != 0 {
		t.Fatalf("renewals = %d, want 0 on an expired deadline", res.summary.Renewals)
	}
	if after := countHeartbeats(t, m); after != before {
		t.Fatalf("durable heartbeat events = %d, want %d", after, before+1)
	}
}

// TestRunRejectsIntervalAtOrBeyondTTL closes the misconfiguration a slow loop
// would otherwise be: an interval at the TTL lets the lease lapse before the
// next renewal, so the loop refuses before it parks or writes anything.
func TestRunRejectsIntervalAtOrBeyondTTL(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
	}{
		{"equal to the ttl", 3 * time.Second},
		{"above the ttl", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := testNow()
			hs := newHandshake()
			m, _ := newTestManagerWithOptions(t, &now, run.Options{
				HeartbeatGate:     hs.gate,
				LeaseTTL:          3 * time.Second,
				HeartbeatInterval: tc.interval,
			})
			startTestRun(t, m)
			before := len(inspectRun(t, m).Events)

			res, ok := refusedWithoutParking(t, hs, runLoop(t, m, testBackground))
			if !ok {
				t.Fatal("the loop parked for a misconfigured interval: it must refuse before the first renewal")
			}
			requireDomainKind(t, res.err, domain.ErrorKindInvalidLease)
			if res.summary.Renewals != 0 {
				t.Fatalf("renewals = %d, want 0 for a misconfigured interval", res.summary.Renewals)
			}
			if hs.waits.Load() != 0 {
				t.Fatal("the loop parked for an invalid interval")
			}
			if after := len(inspectRun(t, m).Events); after != before {
				t.Fatalf("events = %d, want the %d pre-existing events untouched", after, before)
			}
		})
	}
}

// TestRunRejectsTerminalRunUpfront: a terminal run has no lease to renew, so
// the loop refuses before its first renewal rather than burning one.
func TestRunRejectsTerminalRunUpfront(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	if _, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}
	before := len(inspectRun(t, m).Events)

	res, ok := refusedWithoutParking(t, hs, runLoop(t, m, testBackground))
	if !ok {
		t.Fatal("the loop parked for a terminal run: it must refuse before the first renewal")
	}
	requireDomainKind(t, res.err, domain.ErrorKindTerminalImmutable)
	if res.summary.Renewals != 0 {
		t.Fatalf("renewals = %d, want 0", res.summary.Renewals)
	}
	if hs.waits.Load() != 0 {
		t.Fatal("the loop ran a renewal for a terminal run")
	}
	if after := len(inspectRun(t, m).Events); after != before {
		t.Fatalf("events = %d, want the %d pre-terminal events unchanged", after, before)
	}
}

// TestRunRejectsUnleasedRun pins the second preflight refusal: a CREATED run
// never held a lease, so there is nothing to renew.
func TestRunRejectsUnleasedRun(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	before := len(inspectRun(t, m).Events)

	res, ok := refusedWithoutParking(t, hs, runLoop(t, m, testBackground))
	if !ok {
		t.Fatal("the loop parked for an unleased run: it must refuse before the first renewal")
	}
	requireDomainKind(t, res.err, domain.ErrorKindLeaseNotOwned)
	if res.summary.Renewals != 0 {
		t.Fatalf("renewals = %d, want 0", res.summary.Renewals)
	}
	if durables := countHeartbeats(t, m); durables != 0 {
		t.Fatalf("durable heartbeat events = %d, want 0", durables)
	}
	if after := len(inspectRun(t, m).Events); after != before {
		t.Fatalf("events = %d, want the %d pre-existing events unchanged", after, before)
	}
}

// TestRunRejectsNilContext keeps the same caller contract as Close: the
// context is what bounds the loop, so a nil one is rejected before any store
// access and before any renewal.
func TestRunRejectsNilContext(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	before := countHeartbeats(t, m)

	var nilContext context.Context
	res, ok := refusedWithoutParking(t, hs, runLoop(t, m, nilContext))
	if !ok {
		t.Fatal("the loop parked for a nil context: it must refuse before any store access")
	}
	requireDomainKind(t, res.err, domain.ErrorKindInvalidRecord)
	if res.summary.Renewals != 0 {
		t.Fatalf("renewals = %d, want 0", res.summary.Renewals)
	}
	if hs.waits.Load() != 0 {
		t.Fatal("a nil context reached the loop's gate")
	}
	if after := countHeartbeats(t, m); after != before {
		t.Fatalf("durable heartbeat events = %d, want %d", after, before+1)
	}
}

// TestRunStopsOnLeaseExpiryBeforeRenewing is the falsification of the loop's
// fail-closed contract: a lapsed lease must surface as LEASE_EXPIRED, never as
// a clean exit, and must leave no renewal behind.
func TestRunStopsOnLeaseExpiryBeforeRenewing(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	before := countHeartbeats(t, m)

	// The lease lapses while the caller is away; a loop that starts afterwards
	// must not renew it.
	now = now.Add(2 * time.Hour)

	res := waitForLoop(t, runLoop(t, m, testBackground))
	requireRunstoreKind(t, res.err, domain.ErrorKindLeaseExpired)
	if res.summary.Renewals != 0 {
		t.Fatalf("renewals = %d, want 0 for a lapsed lease", res.summary.Renewals)
	}
	if after := countHeartbeats(t, m); after != before {
		t.Fatalf("durable heartbeat events = %d, want %d (no renewal on a lapsed lease)", after, before+1)
	}
	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want the run untouched in RUNNING", insp.Report.Status)
	}
}

// TestRunStopsWhenAnotherHolderReclaims covers the fencing outcome: a run
// reclaimed by another holder must stop the loop with STALE_LEASE, so a zombie
// never keeps writing into a run it no longer owns.
func TestRunStopsWhenAnotherHolderReclaims(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, root := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	lease := startTestRun(t, m)
	if lease.Generation != 1 {
		t.Fatalf("generation = %d, want 1", lease.Generation)
	}
	peer := openPeer(t, root, &now)
	other := openManagerOn(t, root, &now, "holder-2", run.Options{LeaseTTL: time.Hour})

	out := runLoop(t, m, testBackground)

	// The loop is parked with its first renewal durable and nothing in the
	// store, so everything below settles before the next renewal observes it.
	hs.awaitPark(t)
	now = now.Add(2 * time.Hour)
	reclaimed, _, err := other.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	if reclaimed.Generation != 2 {
		t.Fatalf("reclaimed generation = %d, want 2", reclaimed.Generation)
	}
	hs.releaseRenewal(t)

	res := waitForLoop(t, out)
	requireRunstoreKind(t, res.err, domain.ErrorKindStaleLease)
	if res.summary.Renewals != 1 {
		t.Fatalf("renewals = %d, want 1 (the first succeeded, the second was fenced)", res.summary.Renewals)
	}
	if durables := countPeerHeartbeats(t, peer); durables != 1 {
		t.Fatalf("durable heartbeat events = %d, want 2", durables)
	}
}

// TestRunStopsOnStoreShutdown: a store closed while the loop is parked must
// stop the loop with STORE_CLOSED rather than leave it writing into a dead
// root.
func TestRunStopsOnStoreShutdown(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, root := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	peer := openPeer(t, root, &now)

	out := runLoop(t, m, testBackground)
	hs.awaitPark(t)

	if err := m.CloseStore(testBackground); err != nil {
		t.Fatalf("CloseStore = %v, want nil", err)
	}
	hs.releaseRenewal(t)

	res := waitForLoop(t, out)
	requireRunstoreKind(t, res.err, domain.ErrorKindStoreClosed)
	if res.summary.Renewals != 1 {
		t.Fatalf("renewals = %d, want 1 (the first succeeded, the second was refused)", res.summary.Renewals)
	}
	// The peer store reads what the loop committed before the store closed, so
	// the summary is checked against durable state rather than trusted.
	if durables := countPeerHeartbeats(t, peer); durables != 1 {
		t.Fatalf("durable heartbeat events = %d, want 1", durables)
	}
}

// TestRunStopsWhenAnotherPathTerminalizes the run: the loop notices through the
// store's TERMINAL_IMMUTABLE instead of renewing a lease the terminal write
// already released.
func TestRunStopsWhenAnotherPathTerminalizes(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)

	out := runLoop(t, m, testBackground)
	hs.awaitPark(t)

	if _, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, "done elsewhere"); err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}
	hs.releaseRenewal(t)

	res := waitForLoop(t, out)
	requireRunstoreKind(t, res.err, domain.ErrorKindTerminalImmutable)
	if res.summary.Renewals != 1 {
		t.Fatalf("renewals = %d, want 1 (the first succeeded, the second found a terminal run)", res.summary.Renewals)
	}
	if durables := countHeartbeats(t, m); durables != 1 {
		t.Fatalf("durable heartbeat events = %d, want 1 (the terminal write added no renewal)", durables)
	}
	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusCompleted {
		t.Fatalf("status = %s, want COMPLETED", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventReconciled); got != 0 {
		t.Fatalf("reconciled events = %d, want 0 (a normal Finish never reconciles)", got)
	}
}

// TestRunIsResumableAfterReclaim proves an interrupted loop leaves resumable
// durable state: the lapsed lease is reclaimed, and a restarted loop renews the
// reclaimed lease and stops cleanly on the caller's cancellation.
func TestRunIsResumableAfterReclaim(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, root := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)
	other := openManagerOn(t, root, &now, "holder-2", run.Options{})

	out := runLoop(t, m, testBackground)
	hs.awaitPark(t)

	// The lease lapses while the caller is away and a second holder reclaims
	// the run, so the parked loop's next renewal is fenced.
	now = now.Add(2 * time.Hour)
	reclaimed, _, err := other.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	if reclaimed.Generation != 2 {
		t.Fatalf("reclaimed generation = %d, want 2", reclaimed.Generation)
	}
	hs.releaseRenewal(t)

	res := waitForLoop(t, out)
	requireRunstoreKind(t, res.err, domain.ErrorKindStaleLease)

	// The reclaim handed generation 2 to another holder, so the original
	// manager can only renew it by presenting the durable lease it reads: the
	// fence is the generation, not the holder name.
	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	resumedOut := runLoop(t, m, ctx)
	hs.awaitPark(t)
	cancel()

	resumed := waitForLoop(t, resumedOut)
	requireDomainKind(t, resumed.err, domain.ErrorKindCancelled)
	if resumed.summary.Renewals != 1 {
		t.Fatalf("renewals = %d, want 1 (the resumed loop's first renewal)", resumed.summary.Renewals)
	}
	if durables := countHeartbeats(t, m); durables != resumed.summary.Renewals+1 {
		t.Fatalf("durable heartbeat events = %d, want %d", durables, resumed.summary.Renewals+1)
	}
}

// TestRunSummarisesItsSpan checks the reported span uses the manager's injected
// clock, so an operator sees the same time base the store's events carry.
func TestRunSummarisesItsSpan(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	out := runLoop(t, m, ctx)
	hs.awaitPark(t)

	started := now
	later := now.Add(5 * time.Minute)
	now = later
	cancel()

	res := waitForLoop(t, out)
	requireDomainKind(t, res.err, domain.ErrorKindCancelled)
	if !res.summary.StartedAt.Equal(started) {
		t.Fatalf("startedAt = %s, want %s (the manager's clock when the loop began)", res.summary.StartedAt, started)
	}
	if !res.summary.StoppedAt.Equal(later) {
		t.Fatalf("stoppedAt = %s, want %s (the manager's clock when the loop stopped)", res.summary.StoppedAt, later)
	}
	if res.summary.RunID != testRunID {
		t.Fatalf("runID = %q, want %q", res.summary.RunID, testRunID)
	}
}
