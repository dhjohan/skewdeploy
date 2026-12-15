package run_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/execution"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

// fakeContainerID is the id oci.FakeRuntime assigns to the first container
// created by a fresh fake.
const fakeContainerID = "fake-container-1"

// TestSupervisedExecutionCompletesWithHeartbeat is the future CLI's wiring
// proven end to end: the real manager renews the run's lease while the
// executor supervises a hardened command, the caller's own cancellation is
// not mistaken for lease loss, and Run.Close's real verifier removes the
// recorded container.
func TestSupervisedExecutionCompletesWithHeartbeat(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	rt := newNamedFakeRuntime()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		HeartbeatGate: hs.gate,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	loop := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)
	if got := countHeartbeats(t, m); got != 1 {
		t.Fatalf("heartbeats after the first park = %d, want 1", got)
	}

	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: loop.leaseLost,
		Wait: func(context.Context) error {
			rt.SetState(fakeContainerID, oci.State{Exited: true, ExitCode: 0})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	const name = "cell-0"
	ev, err := ex.Execute(testBackground, supervisedRequest(name, time.Minute))
	requireSupervisedEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeCompleted {
		t.Fatalf("outcome = %q, want COMPLETED", ev.Outcome)
	}
	if ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("exit code = %v, want observed 0", ev.ExitCode)
	}
	if forwarded := len(loop.leaseLost); forwarded != 0 {
		t.Fatalf("lease-loss values forwarded during healthy execution = %d, want 0", forwarded)
	}
	assertNoRuntimeRemove(t, rt)

	peer := openPeer(t, root, &now)
	set, err := peer.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(set) != 1 {
		t.Fatalf("ledger resources = %d, want 1", len(set))
	}
	res := resourceByKey(t, set, "container:"+name)
	if res.Kind != "container" {
		t.Fatalf("ledger kind = %q, want container", res.Kind)
	}
	if res.VerifiedRemoved || res.RemovedAt != nil {
		t.Fatalf("ledger entry = %+v, want recorded but not removed before close", res)
	}

	cancel()
	loopRes := waitForLoop(t, loop.result)
	requireDomainKind(t, loopRes.err, domain.ErrorKindCancelled)
	if run.IsLeaseLoss(loopRes.err) {
		t.Fatalf("caller cancellation classified as lease loss: %v", loopRes.err)
	}
	if forwarded := len(loop.leaseLost); forwarded != 0 {
		t.Fatalf("lease-loss values forwarded on caller cancellation = %d, want 0", forwarded)
	}

	closed, err := m.Close(testBackground, testRunID, domain.RunOutcomeCompleted, "supervised execution completed")
	if err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusCompleted || closed.Terminal == nil ||
		closed.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("closed record = %+v, want COMPLETED terminal outcome", closed)
	}
	insp := inspectRun(t, m)
	if got := countEvents(insp.Events, domain.RunEventResourceRemove); got != 1 {
		t.Fatalf("verified-removal events = %d, want 1", got)
	}
	if got := countEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want 1", got)
	}
	if _, err := rt.Inspect(testBackground, name); !oci.IsNotFound(err) {
		t.Fatalf("Inspect(%q) after close = %v, want not-found", name, err)
	}
	if got := countRuntimeCalls(rt, "remove:"); got != 1 {
		t.Fatalf("runtime remove calls = %d, want 1 (close only, never the executor)", got)
	}
}

// TestSupervisedExecutionHeartbeatLost proves the real reclaim path reaches
// the executor as HEARTBEAT_LOST: the heartbeat loop is fenced by a second
// holder, run.IsLeaseLoss forwards exactly that classification, and the
// executor stops the still-running workload without removing it.
func TestSupervisedExecutionHeartbeatLost(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	rt := newNamedFakeRuntime()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		HeartbeatGate: hs.gate,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	loop := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)

	poll := newPollHandshake()
	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: loop.leaseLost,
		Wait:      poll.gate,
	})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	const name = "cell-1"
	execOut := executeSupervised(t, testBackground, ex, supervisedRequest(name, 4*time.Hour))
	poll.awaitPark(t)

	// The lease lapses while the executor is parked, and another holder
	// reclaims generation 2: the loop's next renewal is fenced.
	now = now.Add(2 * time.Hour)
	secondary := openManagerOn(t, root, &now, run.Options{
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	reclaimed, _, err := secondary.Reclaim(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Reclaim = %v, want nil", err)
	}
	if reclaimed.Generation != 2 {
		t.Fatalf("reclaimed generation = %d, want 2", reclaimed.Generation)
	}
	hs.releaseRenewal(t)

	loopRes := waitForLoop(t, loop.result)
	requireRunstoreKind(t, loopRes.err, domain.ErrorKindStaleLease)
	if !run.IsLeaseLoss(loopRes.err) {
		t.Fatalf("IsLeaseLoss(%v) = false, want true for a reclaimed lease", loopRes.err)
	}
	if forwarded := len(loop.leaseLost); forwarded != 1 {
		t.Fatalf("lease-loss values forwarded = %d, want 1", forwarded)
	}

	poll.releaseOnce(t)
	res := waitForExecution(t, execOut)
	requireSupervisedEvidence(t, res.evidence, res.err)
	if res.evidence.Outcome != domain.ExecutionOutcomeHeartbeatLost {
		t.Fatalf("outcome = %q, want HEARTBEAT_LOST (ownership loss outranks an unobserved exit)", res.evidence.Outcome)
	}
	if res.evidence.Failure != nil {
		t.Fatalf("failure = %+v, want nil (the detached stop succeeded)", res.evidence.Failure)
	}
	requireRuntimeCall(t, rt, "stop:"+fakeContainerID)
	assertNoRuntimeRemove(t, rt)

	closed, err := secondary.Close(testBackground, testRunID, domain.RunOutcomeFailed,
		"lease reclaimed during supervised execution")
	if err != nil {
		t.Fatalf("secondary Close = %v, want nil", err)
	}
	if closed.Status != domain.RunStatusFailed || closed.Terminal == nil ||
		closed.Terminal.Outcome != domain.RunOutcomeFailed {
		t.Fatalf("closed record = %+v, want FAILED terminal outcome", closed)
	}
	insp := inspectRun(t, secondary)
	if got := countEvents(insp.Events, domain.RunEventResourceRemove); got != 1 {
		t.Fatalf("verified-removal events = %d, want 1", got)
	}
	if got := countEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("close-failed events = %d, want 0", got)
	}
	if _, err := rt.Inspect(testBackground, name); !oci.IsNotFound(err) {
		t.Fatalf("Inspect(%q) after secondary close = %v, want not-found", name, err)
	}
	if got := countRuntimeCalls(rt, "remove:"); got != 1 {
		t.Fatalf("runtime remove calls = %d, want 1 (close only, never the executor)", got)
	}
}

// TestSupervisedExecutionCallerCancelIsNotLeaseLoss is the falsification of
// naive wiring that forwards every Manager.Run error as lease loss: an
// ordinary caller cancellation must stay CANCELLED, and the executor must
// still stop the workload on a detached context.
func TestSupervisedExecutionCallerCancelIsNotLeaseLoss(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	rt := newNamedFakeRuntime()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	loop := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)

	poll := newPollHandshake()
	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: loop.leaseLost,
		Wait:      poll.gate,
	})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	const name = "cell-2"
	execOut := executeSupervised(t, ctx, ex, supervisedRequest(name, time.Hour))
	poll.awaitPark(t)

	cancel()

	loopRes := waitForLoop(t, loop.result)
	requireDomainKind(t, loopRes.err, domain.ErrorKindCancelled)
	if run.IsLeaseLoss(loopRes.err) {
		t.Fatalf("caller cancellation classified as lease loss: %v", loopRes.err)
	}
	if forwarded := len(loop.leaseLost); forwarded != 0 {
		t.Fatalf("lease-loss values forwarded on caller cancellation = %d, want 0", forwarded)
	}

	res := waitForExecution(t, execOut)
	requireSupervisedEvidence(t, res.evidence, res.err)
	if res.evidence.Outcome != domain.ExecutionOutcomeCancelled {
		t.Fatalf("outcome = %q, want CANCELLED, never HEARTBEAT_LOST for caller cancellation", res.evidence.Outcome)
	}
	if res.evidence.Failure != nil {
		t.Fatalf("failure = %+v, want nil (the detached stop succeeded)", res.evidence.Failure)
	}
	requireRuntimeCall(t, rt, "stop:"+fakeContainerID)
	assertNoRuntimeRemove(t, rt)
}

// supervisedLoop runs the real heartbeat loop and forwards only a classified
// lease loss to the executor's channel, exactly as the production caller must.
type supervisedLoop struct {
	result    <-chan runResult
	leaseLost chan error
}

func startSupervisedLoop(t *testing.T, m *run.Manager, ctx context.Context) *supervisedLoop {
	t.Helper()
	result := make(chan runResult, 1)
	leaseLost := make(chan error, 1)
	go func() {
		summary, err := m.Run(ctx, testRunID)
		if run.IsLeaseLoss(err) {
			leaseLost <- err
		}
		result <- runResult{summary: summary, err: err}
	}()
	return &supervisedLoop{result: result, leaseLost: leaseLost}
}

// pollHandshake parks the executor inside its poll gate and releases exactly
// one inspection on demand, so the test can install run state while the
// executor is provably not inside the runtime.
type pollHandshake struct {
	parked  chan struct{}
	release chan struct{}
}

func newPollHandshake() *pollHandshake {
	return &pollHandshake{parked: make(chan struct{}), release: make(chan struct{})}
}

func (p *pollHandshake) gate(ctx context.Context) error {
	select {
	case p.parked <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pollHandshake) awaitPark(t *testing.T) {
	t.Helper()
	select {
	case <-p.parked:
	case <-time.After(gateGrace):
		t.Fatal("supervised executor never parked in its poll gate")
	}
}

func (p *pollHandshake) releaseOnce(t *testing.T) {
	t.Helper()
	select {
	case p.release <- struct{}{}:
	case <-time.After(gateGrace):
		t.Fatal("supervised executor never took the released poll")
	}
}

type supervisedResult struct {
	evidence domain.ExecutionEvidence
	err      error
}

func executeSupervised(t *testing.T, ctx context.Context, ex *execution.Executor, req execution.Request) <-chan supervisedResult {
	t.Helper()
	out := make(chan supervisedResult, 1)
	go func() {
		ev, err := ex.Execute(ctx, req)
		out <- supervisedResult{evidence: ev, err: err}
	}()
	return out
}

func waitForExecution(t *testing.T, out <-chan supervisedResult) supervisedResult {
	t.Helper()
	select {
	case res := <-out:
		return res
	case <-time.After(gateGrace):
		t.Fatal("supervised execution did not return within the grace bound")
		return supervisedResult{}
	}
}

// supervisedRequest is a valid hardened request over a digest-pinned image.
// The fake runtime never resolves images, so any well-formed pin is enough.
func supervisedRequest(name string, timeout time.Duration) execution.Request {
	return execution.Request{
		RunID:   testRunID,
		Timeout: timeout,
		Spec: sandbox.Spec{
			Image:            "example.invalid/test@sha256:" + strings.Repeat("a", 64),
			Name:             name,
			Command:          []string{"sh", "-c", "true"},
			UID:              "1000:1000",
			MemoryLimitBytes: 256 << 20,
			CPULimit:         1.0,
			PidsLimit:        128,
			ReadonlyRootfs:   true,
		},
	}
}

func requireSupervisedEvidence(t *testing.T, ev domain.ExecutionEvidence, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Execute error = %v, want nil once execution was attempted", err)
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("evidence does not validate: %v (%+v)", err, ev)
	}
}

// namedFakeRuntime resolves container names to the fake's generated ids. The
// real daemon accepts a name wherever it accepts an id, and the executor's
// ledger records containers by name (`container:<name>`) because the name is
// known before creation. The fake keys only by generated id, so this adapter
// makes the close verifier's name lookups behave exactly as the daemon's do.
type namedFakeRuntime struct {
	*oci.FakeRuntime
	names map[string]string
}

var _ oci.Runtime = (*namedFakeRuntime)(nil)

func newNamedFakeRuntime() *namedFakeRuntime {
	return &namedFakeRuntime{FakeRuntime: oci.NewFakeRuntime(), names: make(map[string]string)}
}

func (r *namedFakeRuntime) Create(ctx context.Context, spec oci.ContainerSpec) (oci.Container, error) {
	c, err := r.FakeRuntime.Create(ctx, spec)
	if err != nil {
		return c, err
	}
	r.names[spec.Name] = c.ID
	return c, nil
}

func (r *namedFakeRuntime) Inspect(ctx context.Context, id string) (oci.State, error) {
	return r.FakeRuntime.Inspect(ctx, r.resolve(id))
}

func (r *namedFakeRuntime) Stop(ctx context.Context, id string, timeout time.Duration) error {
	return r.FakeRuntime.Stop(ctx, r.resolve(id), timeout)
}

func (r *namedFakeRuntime) Remove(ctx context.Context, id string) error {
	return r.FakeRuntime.Remove(ctx, r.resolve(id))
}

func (r *namedFakeRuntime) resolve(id string) string {
	if mapped, ok := r.names[id]; ok {
		return mapped
	}
	return id
}

func countRuntimeCalls(rt *namedFakeRuntime, prefix string) int {
	n := 0
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func requireRuntimeCall(t *testing.T, rt *namedFakeRuntime, call string) {
	t.Helper()
	for _, got := range rt.Calls {
		if got == call {
			return
		}
	}
	t.Fatalf("runtime calls %v do not contain %q", rt.Calls, call)
}

func assertNoRuntimeRemove(t *testing.T, rt *namedFakeRuntime) {
	t.Helper()
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, "remove:") {
			t.Fatalf("executor called %q; verified removal belongs to run close, never the executor (calls %v)", call, rt.Calls)
		}
	}
}
