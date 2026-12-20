package run_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// Ledger fixture names shared by the close tests.
const (
	closeKind = "volume"
	closeKeyA = "volume:a"
	closeKeyB = "volume:b"
	closeKeyC = "volume:c"
)

// startTestRun creates and starts the shared test run, returning its lease.
func startTestRun(t *testing.T, m *run.Manager) *domain.Lease {
	t.Helper()
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	insp := inspectRun(t, m)
	if insp.Report.Lease == nil {
		t.Fatal("started run has no lease")
	}
	return insp.Report.Lease
}

// openPeer opens a second store on the same state root with the shared clock,
// so tests can seed ledger state through the public runstore API without a
// test-only method on Manager.
func openPeer(t *testing.T, root string, now *time.Time) *runstore.Store {
	t.Helper()
	s, err := runstore.Open(root, runstore.Options{Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatalf("runstore.Open(peer) = %v, want nil", err)
	}
	t.Cleanup(func() { _ = s.Close(testBackground) })
	return s
}

// seedResource records one resource before it exists, the ADR-9 ordering.
func seedResource(t *testing.T, peer *runstore.Store, lease *domain.Lease, key string, deps ...string) {
	t.Helper()
	res := domain.LedgerResource{Key: key, Kind: closeKind, CreatedAt: testNow(), DependsOn: deps}
	if err := peer.AddResource(testBackground, testRunID, lease, res); err != nil {
		t.Fatalf("AddResource(%s) = %v, want nil", key, err)
	}
}

// rewriteResourceKind re-records one ledger entry through the peer store, the
// way a same-lease writer outside the close sweep changes the durable set. It
// is the single tamper primitive the final resource-set postconditions must
// catch, whatever key it is aimed at.
func rewriteResourceKind(ctx context.Context, t *testing.T, peer *runstore.Store, lease *domain.Lease, key, kind string) {
	t.Helper()
	err := peer.Mutate(ctx, testRunID, lease, func(tx *runstore.RunTx) error {
		set, err := tx.ReadResources()
		if err != nil {
			return err
		}
		found := false
		for i := range set {
			if set[i].Key != key {
				continue
			}
			set[i].Kind = kind
			found = true
			break
		}
		if !found {
			return errors.New("resource not found: " + key)
		}
		return tx.WriteResources(set)
	})
	if err != nil {
		t.Fatalf("rewrite %s = %v, want nil", key, err)
	}
}

func TestCloseRejectsResourceSetChangeBeforeTerminalWrite(t *testing.T) {
	now := testNow()
	var peer *runstore.Store
	var lease *domain.Lease
	var added int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(ctx context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyA && atomic.AddInt32(&added, 1) == 1 && peer != nil {
				return peer.AddResource(ctx, testRunID, lease, domain.LedgerResource{
					Key:       closeKeyB,
					Kind:      closeKind,
					CreatedAt: testNow(),
				})
			}
			return nil
		},
	})
	lease = startTestRun(t, m)
	peer = openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after the resource set changed", insp.Report.Status)
	}
	if insp.Report.Terminal != nil {
		t.Fatalf("terminal = %+v, want nil", insp.Report.Terminal)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events = %d, want 0", got)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if got := len(set); got != 2 {
		t.Fatalf("resource count = %d, want the original resource plus the concurrent addition", got)
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "retry"); err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
	// The retry is a complete close over the widened set: the added resource is
	// swept too, and the terminal record asserts the caller's outcome.
	insp = inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusCompleted {
		t.Fatalf("status after retry = %s, want COMPLETED", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want exactly 1 after the retry", got)
	}
	final, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, res := range final {
		if res.RemovedAt == nil || !res.VerifiedRemoved || res.CloseError != nil {
			t.Fatalf("resource %q = %+v, want a verified removal with no close error after the retry", res.Key, res)
		}
	}
	for _, key := range []string{closeKeyA, closeKeyB} {
		if got := countRemovalEvents(insp.Events, key); got != 1 {
			t.Fatalf("removal events for %s = %d, want exactly 1 (no duplicate sweep)", key, got)
		}
	}
}

// TestCloseRejectsUnmanagedResourceChangeDuringSweep covers the path a
// key-membership check cannot see: an entry the sweep already moved past (or
// never touched) is edited by a same-lease writer during the sweep. The close
// must refuse to terminalize rather than treat a set it no longer recognizes
// as the set it planned from.
func TestCloseRejectsUnmanagedResourceChangeDuringSweep(t *testing.T) {
	now := testNow()
	var peer *runstore.Store
	var lease *domain.Lease
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(ctx context.Context, res domain.LedgerResource) error {
			// The sweep reaches volume:b first (volume:a is already removed and
			// skipped), so tampering with volume:a here edits an entry that is
			// in no managed set at all: pure set drift, not a close outcome.
			if res.Key == closeKeyB && peer != nil {
				rewriteResourceKind(ctx, t, peer, lease, closeKeyA, "network")
			}
			return nil
		},
	})
	lease = startTestRun(t, m)
	peer = openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	if err := peer.RemoveResource(testBackground, testRunID, lease, closeKeyA,
		testNow().Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource(%s) = %v, want nil", closeKeyA, err)
	}

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after an unmanaged entry changed", insp.Report.Status)
	}
	if insp.Report.Terminal != nil {
		t.Fatalf("terminal = %+v, want nil", insp.Report.Terminal)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events = %d, want 0", got)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if got := len(set); got != 2 {
		t.Fatalf("resource count = %d, want the same 2 entries (nothing added or dropped)", got)
	}
	if res := resourceByKey(t, set, closeKeyA); res.Kind != "network" {
		t.Fatalf("kind = %q, want the rewriter's tampered kind preserved as durable evidence", res.Kind)
	}
}

// TestCloseRejectsManagedResourceTamperingBeforeTerminalWrite is the review
// finding's case: an entry the sweep itself removed is edited afterwards by
// another same-lease writer. Key membership in a managed set is not a
// postcondition, so the close must reject the final state instead of
// terminalizing a set the sweep can no longer vouch for.
func TestCloseRejectsManagedResourceTamperingBeforeTerminalWrite(t *testing.T) {
	now := testNow()
	var peer *runstore.Store
	var lease *domain.Lease
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(ctx context.Context, res domain.LedgerResource) error {
			// volume:a is swept and removed before volume:b is verified, so
			// editing volume:a here edits an entry the sweep already closed.
			if res.Key == closeKeyB && peer != nil {
				rewriteResourceKind(ctx, t, peer, lease, closeKeyA, "network")
			}
			return nil
		},
	})
	lease = startTestRun(t, m)
	peer = openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING after a managed entry was tampered with", insp.Report.Status)
	}
	if insp.Report.Terminal != nil {
		t.Fatalf("terminal = %+v, want nil", insp.Report.Terminal)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events = %d, want 0", got)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	tampered := resourceByKey(t, set, closeKeyA)
	if tampered.Kind != "network" {
		t.Fatalf("kind = %q, want the tampered kind kept durable", tampered.Kind)
	}
	if tampered.RemovedAt == nil {
		t.Fatalf("entry = %+v, want the sweep's removal to stay durable (the tamper is evidence, not an undo)", tampered)
	}

	// The retry takes a fresh preflight: the tampered-but-removed entry is now
	// part of the snapshot, so the close can finish.
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "retry"); err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
	after, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, res := range after {
		if res.RemovedAt == nil {
			t.Fatalf("resource %q = %+v, want removed after the retry", res.Key, res)
		}
	}
	if got := countEvents(inspectRun(t, m).Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want 1 after the retry", got)
	}
}

// TestCloseTreatsConcurrentRemovalAsRemoved covers the one postcondition a
// failed verification must accept: the entry was already removed by another
// holder by the time the failure was recorded. The resource is gone, so the
// sweep must report a verified removal rather than invent a failure for it, and
// no close-failed event may be written for a resource that no longer exists.
func TestCloseTreatsConcurrentRemovalAsRemoved(t *testing.T) {
	now := testNow()
	var peer *runstore.Store
	var lease *domain.Lease
	var failed int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(ctx context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyA && peer != nil && atomic.AddInt32(&failed, 1) == 1 {
				if err := peer.RemoveResource(ctx, testRunID, lease, closeKeyA,
					testNow().Add(time.Minute), true, nil); err != nil {
					t.Fatalf("peer RemoveResource = %v, want nil", err)
				}
				return errors.New("verifier lost the race")
			}
			return nil
		},
	})
	lease = startTestRun(t, m)
	peer = openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("Close = %v, want nil (the entry ended verified-removed)", err)
	}
	if closed.Status != domain.RunStatusCompleted {
		t.Fatalf("status = %s, want COMPLETED", closed.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, closeKeyA)
	if res.RemovedAt == nil || !res.VerifiedRemoved || res.CloseError != nil {
		t.Fatalf("resource = %+v, want a verified removal with no close error", res)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("close-failed events = %d, want 0 for a resource that was already removed", got)
	}
}

// inspectRun reads the run's record and retained events.
func inspectRun(t *testing.T, m *run.Manager) run.Inspection {
	t.Helper()
	insp, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	return insp
}

// eventTypes projects the retained events to their types.
func eventTypes(events []domain.RunEvent) []domain.RunEventType {
	types := make([]domain.RunEventType, len(events))
	for i, e := range events {
		types[i] = e.Type
	}
	return types
}

// countEvents counts retained events of one type.
func countEvents(events []domain.RunEvent, typ domain.RunEventType) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// resourceByKey finds one ledger entry.
func resourceByKey(t *testing.T, set []domain.LedgerResource, key string) domain.LedgerResource {
	t.Helper()
	for _, res := range set {
		if res.Key == key {
			return res
		}
	}
	t.Fatalf("resource %q not found in %+v", key, set)
	return domain.LedgerResource{}
}

// requireDomainKind asserts err carries the wanted domain classification.
func requireDomainKind(t *testing.T, err error, want domain.ErrorKind) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want kind %q", want)
	}
	var runErr *domain.RunError
	if !errors.As(err, &runErr) {
		t.Fatalf("err type = %T (%v), want *domain.RunError", err, err)
	}
	if runErr.Kind != want {
		t.Fatalf("kind = %q, want %q (err=%v)", runErr.Kind, want, err)
	}
}

func TestCloseZeroResources(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCompleted || closed.Lease != nil {
		t.Fatalf("closed = %+v, want COMPLETED with the lease released", closed)
	}
	if closed.Terminal == nil || closed.Terminal.Outcome != domain.RunOutcomeCompleted || closed.Terminal.Reason != "done" {
		t.Fatalf("terminal = %+v, want the COMPLETED outcome with its reason", closed.Terminal)
	}
	if closed.Terminal.Reconciled {
		t.Fatal("normal close set Reconciled = true")
	}

	insp := inspectRun(t, m)
	want := []domain.RunEventType{
		domain.RunEventCreated,
		domain.RunEventLeaseAcquired,
		domain.RunEventStatusChanged, // CREATED -> RUNNING
		domain.RunEventCloseStarted,
		domain.RunEventCloseFinished,
		domain.RunEventStatusChanged, // RUNNING -> COMPLETED
	}
	if got := eventTypes(insp.Events); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestCloseChainOrder(t *testing.T) {
	now := testNow()
	var verified []string
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			verified = append(verified, res.Key)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB, closeKeyA)
	seedResource(t, peer, lease, closeKeyC, closeKeyB)

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	want := []string{closeKeyC, closeKeyB, closeKeyA}
	if !slices.Equal(verified, want) {
		t.Fatalf("verifier order = %v, want %v", verified, want)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, res := range set {
		if res.RemovedAt == nil || !res.VerifiedRemoved || res.CloseError != nil {
			t.Fatalf("resource %q = %+v, want verified removal with no close error", res.Key, res)
		}
	}
}

// TestCloseSweepRenewsLeaseAcrossASlowSweep falsifies the close-sweep lease
// renewal. A slow sweep — many resources, or a degraded daemon — can outlive
// the lease TTL. Before the sweep renewed the lease per resource, the next
// RemoveResource failed LEASE_EXPIRED and aborted a close that was already
// making durable progress. Here a one-minute TTL is consumed by three verifier
// calls totalling 75s; only the per-resource renewal carries the close to a
// terminal record with every resource verified removed.
func TestCloseSweepRenewsLeaseAcrossASlowSweep(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		LeaseTTL: time.Minute,
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			// Each verifier call consumes part of the TTL; three calls push the
			// cumulative sweep past the one-minute lease.
			now = now.Add(25 * time.Second)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	seedResource(t, peer, lease, closeKeyC)

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("Close across a slow sweep = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCompleted {
		t.Fatalf("status = %q, want COMPLETED", closed.Status)
	}
	set, rerr := peer.ReadResources(testBackground, testRunID)
	if rerr != nil {
		t.Fatalf("ReadResources = %v, want nil", rerr)
	}
	if len(set) != 3 {
		t.Fatalf("resource set = %+v, want 3 entries", set)
	}
	for _, res := range set {
		if res.RemovedAt == nil || !res.VerifiedRemoved {
			t.Fatalf("resource %q = %+v, want verified removal", res.Key, res)
		}
	}
}

func TestCloseDiamondOrderIsInsertionIndependent(t *testing.T) {
	insertions := map[string][]string{
		"b-before-c": {closeKeyB, closeKeyC},
		"c-before-b": {closeKeyC, closeKeyB},
	}
	for name, middle := range insertions {
		t.Run(name, func(t *testing.T) {
			now := testNow()
			var verified []string
			m, root := newTestManagerWithOptions(t, &now, run.Options{
				CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
					verified = append(verified, res.Key)
					return nil
				},
			})
			lease := startTestRun(t, m)
			peer := openPeer(t, root, &now)
			seedResource(t, peer, lease, closeKeyA)
			for _, key := range middle {
				seedResource(t, peer, lease, key, closeKeyA)
			}
			seedResource(t, peer, lease, "volume:d", middle...)

			if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
				t.Fatalf("Close = %v, want nil", err)
			}
			set, err := peer.ReadResources(testBackground, testRunID)
			if err != nil {
				t.Fatalf("ReadResources = %v, want nil", err)
			}
			want, err := domain.LedgerCloseOrder(set)
			if err != nil {
				t.Fatalf("LedgerCloseOrder = %v, want nil", err)
			}
			if !slices.Equal(verified, want) {
				t.Fatalf("verifier order = %v, want %v (the domain order)", verified, want)
			}
		})
	}
}

func TestCloseSkipsAlreadyRemoved(t *testing.T) {
	now := testNow()
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	if err := peer.RemoveResource(testBackground, testRunID, lease, closeKeyA,
		testNow().Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource = %v, want nil", err)
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if calls != 0 {
		t.Fatalf("verifier calls = %d, want 0 for an already removed resource", calls)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceRemove); got != 1 {
		t.Fatalf("removal events = %d, want exactly the first removal (no duplicate)", got)
	}
}

// TestCloseRefusesToTerminalizeAndResumesAfterRecovery is the core contract
// test for the incomplete close: with an unverified resource, Close refuses to
// write the terminal record (which would make the leak unrecoverable), keeps
// the durable progress, and a later Close after the verifier recovers removes
// the remainder and terminalizes — exactly once per resource.
func TestCloseRefusesToTerminalizeAndResumesAfterRecovery(t *testing.T) {
	now := testNow()
	var failB atomic.Bool
	failB.Store(true)
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyB && failB.Load() {
				return errors.New("verifier boom")
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)

	// The first close cannot verify B, so the run must stay resumable.
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with an unverified resource = nil, want the close-incomplete error")
	}
	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning || insp.Report.Terminal != nil {
		t.Fatalf("report = %+v, want RUNNING with no terminal record", insp.Report)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if res := resourceByKey(t, set, closeKeyA); res.RemovedAt == nil {
		t.Fatalf("resource %q = %+v, want the verified removal kept as durable progress", closeKeyA, res)
	}
	if res := resourceByKey(t, set, closeKeyB); res.RemovedAt != nil || res.CloseError == nil {
		t.Fatalf("resource %q = %+v, want unremoved with the failure recorded", closeKeyB, res)
	}

	// The verifier recovers; the retry removes the remainder and terminalizes.
	failB.Store(false)
	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	if err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCompleted || closed.Terminal == nil ||
		closed.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("closed = %+v, want the caller's COMPLETED outcome", closed)
	}
	set, err = peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources after retry = %v, want nil", err)
	}
	for _, key := range []string{closeKeyA, closeKeyB} {
		if res := resourceByKey(t, set, key); res.RemovedAt == nil || !res.VerifiedRemoved || res.CloseError != nil {
			t.Fatalf("resource %q = %+v, want verified removal with no close error", key, res)
		}
	}
	insp = inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceRemove); got != 2 {
		t.Fatalf("removal events = %d, want 2 (one per resource across both attempts)", got)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want exactly 1", got)
	}
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 1 {
		t.Fatalf("close-failed events = %d, want the one recorded failure", got)
	}
}

func TestFinishDoesNotRunClose(t *testing.T) {
	now := testNow()
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	if _, err := m.Finish(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Finish = %v, want nil", err)
	}
	if calls != 0 {
		t.Fatalf("Finish invoked the close verifier %d times, want 0", calls)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseStarted); got != 0 {
		t.Fatalf("close-started events after Finish = %d, want 0", got)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if res := resourceByKey(t, set, closeKeyA); res.RemovedAt != nil {
		t.Fatalf("Finish removed resource %q; resource cleanup belongs to Close", res.Key)
	}
}

func TestCloseRecordsVerifierFailure(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyB {
				return errors.New("verifier boom")
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	seedResource(t, peer, lease, closeKeyC)

	// Close must refuse to terminalize while a resource is unverified: the
	// terminal record would make the leak unrecoverable, so the run stays
	// RUNNING and the error names the unverified key.
	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindCommandFailed)
	if !strings.Contains(err.Error(), closeKeyB) {
		t.Fatalf("Close error = %v, want it to name the unverified resource %q", err, closeKeyB)
	}
	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusRunning || insp.Report.Terminal != nil {
		t.Fatalf("report = %+v, want RUNNING with no terminal record after an incomplete close", insp.Report)
	}

	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, key := range []string{closeKeyA, closeKeyC} {
		if res := resourceByKey(t, set, key); res.RemovedAt == nil || !res.VerifiedRemoved {
			t.Fatalf("sibling %q = %+v, want verified removal", key, res)
		}
	}
	failed := resourceByKey(t, set, closeKeyB)
	if failed.RemovedAt != nil || failed.VerifiedRemoved {
		t.Fatalf("failed resource = %+v, want unremoved and unverified", failed)
	}
	if failed.CloseError == nil || failed.CloseError.Kind != domain.ErrorKindCommandFailed {
		t.Fatalf("close error = %+v, want COMMAND_FAILED", failed.CloseError)
	}
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 1 {
		t.Fatalf("close-failed events = %d, want 1", got)
	}
}

func TestCloseRecordsMultipleFailures(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyB || res.Key == closeKeyC {
				return errors.New("verifier boom")
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	seedResource(t, peer, lease, closeKeyC)

	// Both failures block terminalization; the error names both unverified keys.
	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindCommandFailed)
	if !strings.Contains(err.Error(), closeKeyB) || !strings.Contains(err.Error(), closeKeyC) {
		t.Fatalf("Close error = %v, want it to name both unverified resources", err)
	}
	if insp := inspectRun(t, m); insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %q, want RUNNING after an incomplete close", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, key := range []string{closeKeyB, closeKeyC} {
		res := resourceByKey(t, set, key)
		if res.RemovedAt != nil || res.CloseError == nil {
			t.Fatalf("resource %q = %+v, want unremoved with a retained close error", key, res)
		}
	}
	if res := resourceByKey(t, set, closeKeyA); res.RemovedAt == nil {
		t.Fatalf("independent sibling = %+v, want removed", res)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 2 {
		t.Fatalf("close-failed events = %d, want 2", got)
	}
}

func TestCloseFailingDependencyKeepsBothStates(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyB {
				return errors.New("verifier boom")
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB, closeKeyA)

	// The dependent fails verification, so the close is incomplete and the run
	// stays resumable even though its dependency was removed.
	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindCommandFailed)
	if insp := inspectRun(t, m); insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %q, want RUNNING after an incomplete close", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if dependent := resourceByKey(t, set, closeKeyB); dependent.RemovedAt != nil || dependent.CloseError == nil {
		t.Fatalf("dependent = %+v, want unremoved with its error retained", dependent)
	}
	if base := resourceByKey(t, set, closeKeyA); base.RemovedAt == nil {
		t.Fatalf("dependency = %+v, want removed after its dependent closed", base)
	}
}

func TestCloseRejectsCycleBeforeAnyWrite(t *testing.T) {
	now := testNow()
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	cyclic := []domain.LedgerResource{
		{Key: closeKeyA, Kind: closeKind, CreatedAt: testNow(), DependsOn: []string{closeKeyB}},
		{Key: closeKeyB, Kind: closeKind, CreatedAt: testNow(), DependsOn: []string{closeKeyA}},
	}
	if err := peer.Mutate(testBackground, testRunID, lease, func(tx *runstore.RunTx) error {
		return tx.WriteResources(cyclic)
	}); err != nil {
		t.Fatalf("WriteResources(cyclic) = %v, want nil", err)
	}

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)
	if calls != 0 {
		t.Fatalf("verifier calls = %d, want 0 for a cyclic ledger", calls)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseStarted); got != 0 {
		t.Fatalf("close-started events = %d, want 0", got)
	}
	if insp.Report.Status != domain.RunStatusRunning || insp.Report.Lease == nil {
		t.Fatalf("report = %+v, want the run untouched in RUNNING with its lease", insp.Report)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, res := range set {
		if res.RemovedAt != nil {
			t.Fatalf("resource %q was removed despite the cycle", res.Key)
		}
	}
}

func TestCloseRejectsInvalidRequests(t *testing.T) {
	t.Run("close from created", func(t *testing.T) {
		now := testNow()
		m, _ := newTestManager(t, &now)
		if _, err := m.Create(testBackground, testRunID); err != nil {
			t.Fatalf("Create = %v, want nil", err)
		}
		_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "too early")
		requireDomainKind(t, err, domain.ErrorKindInvalidTransition)
	})

	t.Run("cancelling to completed", func(t *testing.T) {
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
		_, err = m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "wrong outcome")
		requireDomainKind(t, err, domain.ErrorKindInvalidTransition)
	})

	t.Run("unknown outcome", func(t *testing.T) {
		now := testNow()
		m, _ := newTestManager(t, &now)
		startTestRun(t, m)
		_, err := m.Close(testBackground, testRunID, domain.RunOutcome("BOGUS"), "unknown")
		requireDomainKind(t, err, domain.ErrorKindInvalidRecord)
		insp := inspectRun(t, m)
		if got := countEvents(insp.Events, domain.RunEventCloseStarted); got != 0 {
			t.Fatalf("close-started events = %d, want 0", got)
		}
		if insp.Report.Status != domain.RunStatusRunning {
			t.Fatalf("status = %s, want RUNNING", insp.Report.Status)
		}
	})
}

func TestCloseCancellingToCancelled(t *testing.T) {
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

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCancelled, "cancelled")
	if err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCancelled || closed.Terminal == nil ||
		closed.Terminal.Outcome != domain.RunOutcomeCancelled {
		t.Fatalf("closed = %+v, want CANCELLED status and outcome", closed)
	}
}

func TestCloseRequiresLiveLeaseThenReclaims(t *testing.T) {
	now := testNow()
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	now = now.Add(2 * time.Hour)
	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindLeaseExpired)
	if calls != 0 {
		t.Fatalf("verifier calls = %d, want 0 after lease expiry", calls)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseStarted); got != 0 {
		t.Fatalf("close-started events = %d, want 0", got)
	}

	reclaimed, _, err := m.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	if reclaimed.Generation != 2 {
		t.Fatalf("reclaimed generation = %d, want 2", reclaimed.Generation)
	}
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close after Reclaim = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("verifier calls = %d, want 1 after the successful close", calls)
	}
}

func TestCloseTwiceIsTerminalImmutable(t *testing.T) {
	now := testNow()
	var calls int32
	m, _ := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	startTestRun(t, m)
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("first Close = %v, want nil", err)
	}
	eventsAfterFirst := len(inspectRun(t, m).Events)
	callsAfterFirst := atomic.LoadInt32(&calls)

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "again")
	requireDomainKind(t, err, domain.ErrorKindTerminalImmutable)
	if got := atomic.LoadInt32(&calls); got != callsAfterFirst {
		t.Fatalf("verifier calls after second close = %d, want %d", got, callsAfterFirst)
	}
	if got := len(inspectRun(t, m).Events); got != eventsAfterFirst {
		t.Fatalf("events after second close = %d, want %d", got, eventsAfterFirst)
	}
}

func TestConcurrentClosesHaveOneWinner(t *testing.T) {
	now := testNow()
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			if atomic.AddInt32(&calls, 1) == 1 {
				close(entered)
				<-release
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	done1 := make(chan error, 1)
	go func() {
		_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "first")
		done1 <- err
	}()
	<-entered

	done2 := make(chan error, 1)
	go func() {
		_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "second")
		done2 <- err
	}()

	// The second close must resolve while the first is still parked in its
	// verifier; if it cannot, the fixture is broken and fails here instead of
	// hanging on the release below.
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("second Close = %v, want it to win while the first is parked", err)
		}
	case err := <-done1:
		t.Fatalf("first Close finished while its verifier was parked: %v", err)
	}
	close(release)
	if err := <-done1; err == nil {
		t.Fatal("first Close = nil, want the classified loser error")
	}

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusCompleted {
		t.Fatalf("status = %s, want COMPLETED", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want exactly 1", got)
	}
}

func TestCloseStaleGenerationDuringSweep(t *testing.T) {
	now := testNow()
	entered := make(chan struct{})
	release := make(chan struct{})
	m1, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			close(entered)
			<-release
			return nil
		},
	})
	lease := startTestRun(t, m1)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	m2 := openManagerOn(t, root, &now, run.Options{})

	done := make(chan error, 1)
	go func() {
		_, err := m1.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "stale")
		done <- err
	}()
	<-entered

	// The lease lapses and another holder reclaims the run while the first
	// close is inside its verifier, with no store lock held.
	now = now.Add(2 * time.Hour)
	if _, _, err := m2.Reclaim(testBackground, testRunID); err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("stale Close = nil, want a fenced failure")
	}

	insp := inspectRun(t, m2)
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status after stale close = %s, want RUNNING (no terminal write by the zombie)", insp.Report.Status)
	}
	if _, err := m2.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "resumed"); err != nil {
		t.Fatalf("Close after reclaim = %v, want nil", err)
	}
}

func TestCloseRedactsReason(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	reason := "password=hunter2\ncontrol\x00 and a long tail " + strings.Repeat("x", 2000)
	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeFailed, reason)
	if err != nil {
		t.Fatalf("Close = %v, want nil", err)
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
}

func TestCloseRedactsCloseError(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, _ domain.LedgerResource) error {
			return errors.New("cleanup failed: password=supersecret\ncontrol\x00 " + strings.Repeat("y", 2000))
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	// The incomplete close error names the key only; it must never echo the
	// verifier's raw message.
	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindCommandFailed)
	if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("Close error echoed the verifier message: %q", err.Error())
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, closeKeyA)
	if res.CloseError == nil {
		t.Fatal("close error was dropped")
	}
	message := res.CloseError.Message
	if strings.Contains(message, "supersecret") {
		t.Fatalf("close error kept a credential-shaped value: %q", message)
	}
	if strings.ContainsAny(message, "\n\x00") {
		t.Fatalf("close error kept control characters: %q", message)
	}
	if len(message) > domain.MaxEventDetailLen {
		t.Fatalf("close error = %d bytes, want at most %d", len(message), domain.MaxEventDetailLen)
	}
	for _, event := range inspectRun(t, m).Events {
		if event.Type != domain.RunEventResourceCloseFailed {
			continue
		}
		if strings.Contains(event.Detail, "supersecret") || strings.Contains(event.Detail, "cleanup failed") {
			t.Fatalf("close-failed event detail echoed the verifier message: %q", event.Detail)
		}
	}
}

func TestCloseCancellationMidSweepResumes(t *testing.T) {
	now := testNow()
	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	var cancelled int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyB && atomic.AddInt32(&cancelled, 1) == 1 {
				cancel()
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	seedResource(t, peer, lease, closeKeyC)

	if _, err := m.Close(ctx, testRunID, domain.RunOutcomeCompleted, "cancelled"); err == nil {
		t.Fatal("Close with a mid-sweep cancellation = nil, want a classified error")
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events after cancellation = %d, want 0", got)
	}
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status after cancellation = %s, want RUNNING (no terminal record)", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if res := resourceByKey(t, set, closeKeyA); res.RemovedAt == nil {
		t.Fatalf("early removal = %+v, want durable after cancellation", res)
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "resumed"); err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
	insp = inspectRun(t, m)
	for _, key := range []string{closeKeyA, closeKeyB, closeKeyC} {
		if got := countRemovalEvents(insp.Events, key); got != 1 {
			t.Fatalf("removal events for %s = %d, want exactly 1 (no duplicates on retry)", key, got)
		}
	}
}

// countRemovalEvents counts removal events for one resource key.
func countRemovalEvents(events []domain.RunEvent, key string) int {
	n := 0
	for _, e := range events {
		if e.Type == domain.RunEventResourceRemove && strings.Contains(e.Detail, "key="+key) {
			n++
		}
	}
	return n
}

func TestCloseFailureRecordingAbortsWithoutTerminal(t *testing.T) {
	now := testNow()
	var attempts int32
	var resourcesPath string
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(_ context.Context, res domain.LedgerResource) error {
			if res.Key == closeKeyA && atomic.AddInt32(&attempts, 1) == 1 {
				// Corrupt the ledger so recording this failure itself fails:
				// the sweep must abort rather than write a terminal outcome
				// with incomplete evidence. The original bytes are restored
				// before the retry below.
				if err := os.WriteFile(resourcesPath, []byte("{"), 0o600); err != nil {
					return err
				}
				return errors.New("verifier boom")
			}
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)
	seedResource(t, peer, lease, closeKeyB)
	resourcesPath = filepath.Join(root, "runs", testRunID, "resources.json")
	original, err := os.ReadFile(resourcesPath) //nolint:gosec // test-only: the path is this test's own t.TempDir run directory
	if err != nil {
		t.Fatalf("ReadFile(resources.json) = %v, want nil", err)
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with an unrecordable failure = nil, want a classified error")
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events = %d, want 0", got)
	}
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING (no terminal record)", insp.Report.Status)
	}

	if err := os.WriteFile(resourcesPath, original, 0o600); err != nil { //nolint:gosec // test-only: restoring this test's own fixture file
		t.Fatalf("restore resources.json = %v, want nil", err)
	}
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "resumed"); err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
}

func TestCloseStoreSeparateFromRunClose(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("run Close = %v, want nil", err)
	}
	if err := m.CloseStore(testBackground); err != nil {
		t.Fatalf("CloseStore = %v, want nil", err)
	}
	_, err := m.Inspect(testBackground, testRunID)
	requireRunstoreKind(t, err, domain.ErrorKindStoreClosed)
}

func TestCloseRevalidatesFinalTransition(t *testing.T) {
	now := testNow()
	var peer *runstore.Store
	var lease *domain.Lease
	var moved int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(ctx context.Context, _ domain.LedgerResource) error {
			if atomic.AddInt32(&moved, 1) != 1 || peer == nil {
				return nil
			}
			rec, err := peer.ReadRecord(ctx, testRunID)
			if err != nil {
				return err
			}
			rec.Status = domain.RunStatusCancelling
			rec.UpdatedAt = now
			return peer.WriteRecord(ctx, testRunID, lease, rec)
		},
	})
	lease = startTestRun(t, m)
	peer = openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	_, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidTransition)

	insp := inspectRun(t, m)
	if insp.Report.Status != domain.RunStatusCancelling {
		t.Fatalf("status = %s, want CANCELLING after the interleaved change", insp.Report.Status)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 0 {
		t.Fatalf("close-finished events = %d, want 0", got)
	}
	if insp.Report.Terminal != nil {
		t.Fatalf("terminal = %+v, want nil", insp.Report.Terminal)
	}
}

func TestCloseNilContextIsClassified(t *testing.T) {
	now := testNow()
	var calls int32
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: func(context.Context, domain.LedgerResource) error {
			atomic.AddInt32(&calls, 1)
			return nil
		},
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedResource(t, peer, lease, closeKeyA)

	var nilContext context.Context
	_, err := m.Close(nilContext, testRunID, domain.RunOutcomeCompleted, "done")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)
	if calls != 0 {
		t.Fatalf("verifier calls = %d, want 0 for a missing context", calls)
	}
	// The rejection precedes the whole shutdown path: no close-started event,
	// no removal, no terminal record, and a run that can still be closed.
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventCloseStarted); got != 0 {
		t.Fatalf("close-started events = %d, want 0", got)
	}
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING", insp.Report.Status)
	}
	if insp.Report.Terminal != nil {
		t.Fatalf("terminal = %+v, want nil", insp.Report.Terminal)
	}
	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close with a context = %v, want nil", err)
	}
}

func TestFinishRejectsUnknownOutcomeBeforeEvents(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)

	_, err := m.Finish(testBackground, testRunID, domain.RunOutcome("BOGUS"), "unknown")
	requireDomainKind(t, err, domain.ErrorKindInvalidRecord)

	insp := inspectRun(t, m)
	if len(insp.Events) != 3 {
		t.Fatalf("events = %+v, want the three pre-terminal events unchanged", insp.Events)
	}
	if insp.Report.Status != domain.RunStatusRunning || insp.Report.Lease == nil {
		t.Fatalf("report = %+v, want the run untouched in RUNNING with its lease", insp.Report)
	}
}
