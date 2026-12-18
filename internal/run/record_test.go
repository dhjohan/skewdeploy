package run_test

import (
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// Ledger kinds used by the record tests; `closeKind` (closeKind, from
// close_test.go) covers volumes.
const (
	recordKindNetwork   = "network"
	recordKindContainer = "container"
	recordKeyVolume1    = "volume:vol-1"
	recordKeyNetwork1   = "network:net-1"
)

// TestRecordResourceRecordsBeforeCreate: the entry is durable (with its
// audit event) before any underlying object exists — the ADR-9 ordering
// the sandbox compile path relies on.
func TestRecordResourceRecordsBeforeCreate(t *testing.T) {
	now := testNow()
	m, root := newTestManager(t, &now)
	startTestRun(t, m)
	peer := openPeer(t, root, &now)

	res := domain.LedgerResource{Key: recordKeyVolume1, Kind: closeKind, CreatedAt: testNow()}
	if err := m.RecordResource(testBackground, testRunID, res); err != nil {
		t.Fatalf("RecordResource = %v, want nil", err)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	got := resourceByKey(t, set, recordKeyVolume1)
	if got.RemovedAt != nil || got.VerifiedRemoved {
		t.Fatalf("resource = %+v, want a fresh unremoved entry", got)
	}
	insp := inspectRun(t, m)
	if n := countEvents(insp.Events, domain.RunEventResourceAdded); n != 1 {
		t.Fatalf("LEDGER_RESOURCE_ADDED events = %d, want 1", n)
	}
}

// TestRecordResourceRefusals: terminal runs, unknown runs, nil context, and
// duplicate keys are all refused classified — recording is a fenced write,
// not a best-effort note.
func TestRecordResourceRefusals(t *testing.T) {
	now := testNow()
	m, _ := newTestManager(t, &now)
	startTestRun(t, m)
	res := domain.LedgerResource{Key: recordKeyVolume1, Kind: closeKind, CreatedAt: testNow()}

	if err := m.RecordResource(testBackground, testRunID, res); err != nil {
		t.Fatalf("RecordResource = %v, want nil", err)
	}
	if err := m.RecordResource(testBackground, testRunID, res); err == nil {
		t.Fatal("duplicate RecordResource = nil, want a classified refusal")
	}
	//nolint:staticcheck // deliberately passing a nil context to pin the refusal
	if err := m.RecordResource(nil, testRunID, domain.LedgerResource{Key: "volume:vol-2", Kind: closeKind, CreatedAt: testNow()}); err == nil {
		t.Fatal("nil-context RecordResource = nil, want INVALID_RECORD")
	} else {
		requireDomainKind(t, err, domain.ErrorKindInvalidRecord)
	}
	if err := m.RecordResource(testBackground, "run-9999-zzzz", res); err == nil {
		t.Fatal("unknown-run RecordResource = nil, want RECORD_NOT_FOUND")
	} else {
		requireRunstoreKind(t, err, domain.ErrorKindRecordNotFound)
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	err := m.RecordResource(testBackground, testRunID, domain.LedgerResource{Key: "volume:vol-3", Kind: closeKind, CreatedAt: testNow()})
	requireDomainKind(t, err, domain.ErrorKindTerminalImmutable)
}

// TestRecordResourceDependencyOrderClose: network recorded first, container
// (depending on the network) second, volume third; Close removes in
// reverse-dependency order — container before network — each proven gone.
func TestRecordResourceDependencyOrderClose(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	rt.SeedNetwork("net-1", true)
	created, err := rt.Create(testBackground, oci.ContainerSpec{Name: "cell-0", Image: "docker.io/library/alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil {
		t.Fatalf("fake Create = %v, want nil", err)
	}
	if err := rt.Start(testBackground, created.ID); err != nil {
		t.Fatalf("fake Start = %v, want nil", err)
	}
	rt.SeedVolume("vol-1")

	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	startTestRun(t, m)
	peer := openPeer(t, root, &now)

	// Record-before-create, dependency order: network, then the container
	// that depends on it, then the volume.
	for _, res := range []domain.LedgerResource{
		{Key: recordKeyNetwork1, Kind: recordKindNetwork, CreatedAt: testNow()},
		{Key: "container:" + created.ID, Kind: recordKindContainer, CreatedAt: testNow(), DependsOn: []string{recordKeyNetwork1}},
		{Key: recordKeyVolume1, Kind: closeKind, CreatedAt: testNow()},
	} {
		if err := m.RecordResource(testBackground, testRunID, res); err != nil {
			t.Fatalf("RecordResource(%s) = %v, want nil", res.Key, err)
		}
	}
	// A container recorded before its dependency exists is refused by the
	// store's set rule — ordering is enforced, not conventional.
	orphan := domain.LedgerResource{Key: "container:orphan", Kind: recordKindContainer, CreatedAt: testNow(), DependsOn: []string{"network:missing"}}
	if err := m.RecordResource(testBackground, testRunID, orphan); err == nil {
		t.Fatal("RecordResource with a missing dependency = nil, want a classified refusal")
	}

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}

	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, key := range []string{recordKeyNetwork1, "container:" + created.ID, recordKeyVolume1} {
		res := resourceByKey(t, set, key)
		if res.RemovedAt == nil || !res.VerifiedRemoved {
			t.Fatalf("%s = %+v, want verified removal", key, res)
		}
	}

	// Reverse-dependency order in the recorded runtime calls: the
	// container is removed before the network it depends on.
	removeContainerAt, removeNetworkAt := -1, -1
	for i, call := range rt.Calls {
		switch call {
		case "remove:" + created.ID:
			removeContainerAt = i
		case "remove-network:net-1":
			removeNetworkAt = i
		}
	}
	if removeContainerAt < 0 || removeNetworkAt < 0 || removeContainerAt > removeNetworkAt {
		t.Fatalf("removal order container@%d network@%d (calls %v), want container removed before its network",
			removeContainerAt, removeNetworkAt, rt.Calls)
	}
}
