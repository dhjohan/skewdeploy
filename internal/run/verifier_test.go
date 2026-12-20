package run_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// seedKindedResource records one resource of an explicit kind through the peer
// store (the ADR-9 ordering: record before the object exists).
func seedKindedResource(t *testing.T, peer interface {
	AddResource(ctx context.Context, runID string, lease *domain.Lease, res domain.LedgerResource) error
}, lease *domain.Lease, kind, key string,
) {
	t.Helper()
	res := domain.LedgerResource{Key: key, Kind: kind, CreatedAt: testNow()}
	if err := peer.AddResource(testBackground, testRunID, lease, res); err != nil {
		t.Fatalf("AddResource(%s) = %v, want nil", key, err)
	}
}

// TestVerifierRemovesPresentContainer: a container that exists in the runtime
// is removed by the verifier during Close, proven by a second inspect, and
// only then is the ledger entry marked removed.
func TestVerifierRemovesPresentContainer(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	created, err := rt.Create(testBackground, oci.ContainerSpec{Name: "cell-0", Image: "docker.io/library/alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil {
		t.Fatalf("fake Create = %v, want nil", err)
	}
	if err := rt.Start(testBackground, created.ID); err != nil {
		t.Fatalf("fake Start = %v, want nil", err)
	}

	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "container", "container:"+created.ID)

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}

	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "container:"+created.ID)
	if res.RemovedAt == nil || !res.VerifiedRemoved {
		t.Fatalf("resource = %+v, want verified removal", res)
	}
	if _, err := rt.Inspect(testBackground, created.ID); !oci.IsNotFound(err) {
		t.Fatalf("Inspect after close = %v, want not-found (container really gone)", err)
	}
}

// TestVerifierAbsentContainerVerifiesWithoutRemove: an already-absent
// container verifies with no removal attempt.
func TestVerifierAbsentContainerVerifiesWithoutRemove(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "container", "container:ghost")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, "remove:") {
			t.Fatalf("calls = %v, want no removal for an absent container", rt.Calls)
		}
	}
}

// TestVerifierDaemonUnavailableLeavesEntryUnremoved: when the daemon cannot
// be reached, verification fails honestly — the entry stays unremoved with
// the DAEMON_UNAVAILABLE kind recorded, and the close refuses to terminalize
// so the run stays resumable until the daemon is reachable again.
func TestVerifierDaemonUnavailableLeavesEntryUnremoved(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	// What the adapter actually returns when the daemon is unreachable.
	rt.InspectErr = &oci.Error{Kind: oci.FailureKindDaemonUnavailable, Op: "oci inspect-container", Detail: "daemon unreachable"}
	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "container", "container:cell-1")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with an unverified resource = nil, want the close-incomplete error")
	}
	if insp := inspectRun(t, m); insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING (an unverified resource must not terminalize the run)", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "container:cell-1")
	if res.RemovedAt != nil || res.VerifiedRemoved {
		t.Fatalf("resource = %+v, want it unremoved after a failed verification", res)
	}
	if res.CloseError == nil || res.CloseError.Kind != domain.ErrorKindDaemonUnavailable {
		t.Fatalf("close error = %+v, want DAEMON_UNAVAILABLE recorded", res.CloseError)
	}
}

// TestVerifierTimeoutMapsToDomainKind: an OCI TIMEOUT failure lands in the
// ledger as the domain TIMEOUT kind (the ADR-7 attribute rule).
func TestVerifierTimeoutMapsToDomainKind(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	rt.InspectErr = &oci.Error{Kind: oci.FailureKindTimeout, Op: "oci inspect-container", Detail: "operation deadline exceeded"}
	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "container", "container:cell-1")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with an unverified resource = nil, want the close-incomplete error")
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "container:cell-1")
	if res.CloseError == nil || res.CloseError.Kind != domain.ErrorKindTimeout {
		t.Fatalf("close error = %+v, want TIMEOUT recorded", res.CloseError)
	}
}

// stubbornRuntime is a Runtime whose containers never go away: Inspect always
// reports running and Remove is a no-op success. The verifier must refuse.
type stubbornRuntime struct{ oci.Runtime }

func (stubbornRuntime) Inspect(context.Context, string) (oci.State, error) {
	return oci.State{Running: true}, nil
}
func (stubbornRuntime) Remove(context.Context, string) error { return nil }

// TestVerifierStillPresentAfterRemove: a runtime that reports success but
// keeps the container present must fail verification — the entry stays
// unremoved instead of being marked verified on faith.
func TestVerifierStillPresentAfterRemove(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: run.CloseVerifierForRuntime(stubbornRuntime{Runtime: oci.NewFakeRuntime()}),
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "container", "container:cell-1")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with an unverified resource = nil, want the close-incomplete error")
	}
	if insp := inspectRun(t, m); insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING (an unverified resource must not terminalize the run)", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "container:cell-1")
	if res.RemovedAt != nil || res.CloseError == nil {
		t.Fatalf("resource = %+v, want unremoved with a recorded still-present failure", res)
	}
	if !strings.Contains(res.CloseError.Message, "still present") {
		t.Fatalf("close error = %+v, want the still-present explanation", res.CloseError)
	}
}

// TestVerifierNetworkFlow: networks verify and remove through the same
// proof shape as containers/volumes.
func TestVerifierNetworkFlow(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	rt.SeedNetwork("net-1", true)
	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "network", "network:net-1")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "network:net-1")
	if res.RemovedAt == nil || !res.VerifiedRemoved {
		t.Fatalf("resource = %+v, want verified removal", res)
	}
	if _, err := rt.InspectNetwork(testBackground, "net-1"); !oci.IsNotFound(err) {
		t.Fatalf("InspectNetwork after close = %v, want not-found", err)
	}
}

// TestVerifierVolumeFlow: volumes verify and remove through the same proof
// shape as containers.
func TestVerifierVolumeFlow(t *testing.T) {
	now := testNow()
	rt := oci.NewFakeRuntime()
	rt.SeedVolume("vol-1")
	m, root := newTestManagerWithOptions(t, &now, run.Options{CloseVerifier: run.CloseVerifierForRuntime(rt)})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "volume", "volume:vol-1")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	res := resourceByKey(t, set, "volume:vol-1")
	if res.RemovedAt == nil || !res.VerifiedRemoved {
		t.Fatalf("resource = %+v, want verified removal", res)
	}
	if _, err := rt.InspectVolume(testBackground, "vol-1"); !oci.IsNotFound(err) {
		t.Fatalf("InspectVolume after close = %v, want not-found", err)
	}
}

// TestVerifierUnknownKindAndMalformedKey: kinds the runtime does not own and
// keys that disagree with their Kind are refused, leaving the entry
// unremoved with INVALID_RECORD recorded — never silently verified.
func TestVerifierUnknownKindAndMalformedKey(t *testing.T) {
	now := testNow()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		CloseVerifier: run.CloseVerifierForRuntime(oci.NewFakeRuntime()),
	})
	lease := startTestRun(t, m)
	peer := openPeer(t, root, &now)
	seedKindedResource(t, peer, lease, "overlay", "overlay:n1")
	seedKindedResource(t, peer, lease, "container", "volume:vol-9")

	if _, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "done"); err == nil {
		t.Fatal("Close with unverifiable entries = nil, want the close-incomplete error")
	}
	if insp := inspectRun(t, m); insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING (unverifiable entries must not terminalize the run)", insp.Report.Status)
	}
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	for _, key := range []string{"overlay:n1", "volume:vol-9"} {
		res := resourceByKey(t, set, key)
		if res.RemovedAt != nil {
			t.Fatalf("%s removed = %+v, want unremoved (unverifiable entries never verify)", key, res)
		}
		if res.CloseError == nil || res.CloseError.Kind != domain.ErrorKindInvalidRecord {
			t.Fatalf("%s close error = %+v, want INVALID_RECORD", key, res.CloseError)
		}
	}
}
