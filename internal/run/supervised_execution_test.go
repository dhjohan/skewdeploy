package run_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/execution"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/runstore"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

// TestSupervisedExecutionCompletesWithHeartbeat is the future CLI's wiring
// proven end to end: the real manager renews the run's lease while the
// executor supervises a hardened command, the caller's own cancellation is
// not mistaken for lease loss, and Run.Close's real verifier removes the
// recorded container.
func TestSupervisedExecutionCompletesWithHeartbeat(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	rt := oci.NewFakeRuntime()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		HeartbeatGate: hs.gate,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	result, leaseLost := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)
	if got := countHeartbeats(t, m); got != 1 {
		t.Fatalf("heartbeats after the first park = %d, want 1", got)
	}

	const name = "cell-0"
	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: leaseLost,
		Wait: func(context.Context) error {
			rt.SetState(name, oci.State{Exited: true, ExitCode: 0})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	ev, err := ex.Execute(testBackground, supervisedRequest(name, time.Minute))
	requireSupervisedEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeCompleted {
		t.Fatalf("outcome = %q, want COMPLETED", ev.Outcome)
	}
	if ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("exit code = %v, want observed 0", ev.ExitCode)
	}
	if forwarded := len(leaseLost); forwarded != 0 {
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
	waitForLoop(t, result)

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
// holder, the test-local gate forwards exactly that classification, and the
// executor stops the still-running workload without removing it.
func TestSupervisedExecutionHeartbeatLost(t *testing.T) {
	now := testNow()
	hs := newHandshake()
	rt := oci.NewFakeRuntime()
	m, root := newTestManagerWithOptions(t, &now, run.Options{
		HeartbeatGate: hs.gate,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	result, leaseLost := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)

	poll := newHandshake()
	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: leaseLost,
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

	loopRes := waitForLoop(t, result)
	requireRunstoreKind(t, loopRes.err, domain.ErrorKindStaleLease)
	if !isLeaseLoss(loopRes.err) {
		t.Fatalf("isLeaseLoss(%v) = false, want true for a reclaimed lease", loopRes.err)
	}
	if forwarded := len(leaseLost); forwarded != 1 {
		t.Fatalf("lease-loss values forwarded = %d, want 1", forwarded)
	}

	poll.releaseRenewal(t)
	res := waitForExecution(t, execOut)
	requireSupervisedEvidence(t, res.evidence, res.err)
	if res.evidence.Outcome != domain.ExecutionOutcomeHeartbeatLost {
		t.Fatalf("outcome = %q, want HEARTBEAT_LOST (ownership loss outranks an unobserved exit)", res.evidence.Outcome)
	}
	if res.evidence.Failure != nil {
		t.Fatalf("failure = %+v, want nil (the detached stop succeeded)", res.evidence.Failure)
	}
	if got := countRuntimeCalls(rt, "stop:"); got != 1 {
		t.Fatalf("runtime stop calls = %d, want 1 for the still-running workload (calls %v)", got, rt.Calls)
	}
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
	rt := oci.NewFakeRuntime()
	m, _ := newTestManagerWithOptions(t, &now, run.Options{HeartbeatGate: hs.gate})
	startTestRun(t, m)

	ctx, cancel := context.WithCancel(testBackground)
	defer cancel()
	result, leaseLost := startSupervisedLoop(t, m, ctx)
	hs.awaitPark(t)

	poll := newHandshake()
	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{
		Now:       func() time.Time { return now },
		LeaseLost: leaseLost,
		Wait:      poll.gate,
	})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	const name = "cell-2"
	execOut := executeSupervised(t, ctx, ex, supervisedRequest(name, time.Hour))
	poll.awaitPark(t)

	cancel()

	loopRes := waitForLoop(t, result)
	requireDomainKind(t, loopRes.err, domain.ErrorKindCancelled)
	if isLeaseLoss(loopRes.err) {
		t.Fatalf("caller cancellation classified as lease loss: %v", loopRes.err)
	}
	if forwarded := len(leaseLost); forwarded != 0 {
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
	if got := countRuntimeCalls(rt, "stop:"); got != 1 {
		t.Fatalf("runtime stop calls = %d, want 1 for the still-running workload (calls %v)", got, rt.Calls)
	}
	assertNoRuntimeRemove(t, rt)
}

// startSupervisedLoop runs the real heartbeat loop and forwards only a
// classified lease loss to the executor's channel, exactly as the production
// caller must. The result channel carries the loop's classified exit.
func startSupervisedLoop(t *testing.T, m *run.Manager, ctx context.Context) (<-chan runResult, chan error) {
	t.Helper()
	result := make(chan runResult, 1)
	leaseLost := make(chan error, 1)
	go func() {
		summary, err := m.Run(ctx, testRunID)
		if isLeaseLoss(err) {
			leaseLost <- err
		}
		result <- runResult{summary: summary, err: err}
	}()
	return result, leaseLost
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

func countRuntimeCalls(rt *oci.FakeRuntime, prefix string) int {
	n := 0
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, prefix) {
			n++
		}
	}
	return n
}

func assertNoRuntimeRemove(t *testing.T, rt *oci.FakeRuntime) {
	t.Helper()
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, "remove:") {
			t.Fatalf("executor called %q; verified removal belongs to run close, never the executor (calls %v)", call, rt.Calls)
		}
	}
}

// isLeaseLoss is the test-local gate between Manager.Run's classified exits
// and the executor's lease-loss channel. It stays test-only until a production
// caller exists; B1 proves the composition, it does not widen run's API. When
// the first real caller arrives, promote this predicate with the same table.
//
// Only ownership loss may pass: a caller cancellation or deadline forwarded as
// lease loss would be classified HEARTBEAT_LOST, which outranks CANCELLED and
// TIMED_OUT in evidence. Message text is never inspected.
func isLeaseLoss(err error) bool {
	var storeErr *runstore.Error
	if errors.As(err, &storeErr) {
		return isLeaseLossKind(storeErr.Kind)
	}
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return isLeaseLossKind(runErr.Kind)
	}
	return false
}

// isLeaseLossKind is the complete accepted set. LEASE_NOT_OWNED is
// deliberately absent: it is a preflight refusal to start a heartbeat loop,
// not proof that ownership was lost during supervised execution.
func isLeaseLossKind(kind domain.ErrorKind) bool {
	return kind == domain.ErrorKindLeaseExpired || kind == domain.ErrorKindStaleLease
}

// testHeartbeatOp is the operation name the heartbeat loop and store attach
// to their classified exits; the table only distinguishes kinds.
const testHeartbeatOp = "run heartbeat"

// TestIsLeaseLoss pins the gate's classification table. Only ownership loss
// may pass: every other classified or unclassified failure must stay false.
func TestIsLeaseLoss(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil is not lease loss"},
		{
			name: "domain lease expired",
			err:  &domain.RunError{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "domain stale lease",
			err:  &domain.RunError{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "store lease expired",
			err:  &runstore.Error{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "store stale lease",
			err:  &runstore.Error{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp},
			want: true,
		},
		{
			name: "wrapped store stale lease",
			err: fmt.Errorf("heartbeat loop: %w",
				&runstore.Error{Kind: domain.ErrorKindStaleLease, Op: testHeartbeatOp}),
			want: true,
		},
		{
			name: "wrapped domain expiry",
			err: fmt.Errorf("heartbeat loop: %w",
				&domain.RunError{Kind: domain.ErrorKindLeaseExpired, Op: testHeartbeatOp}),
			want: true,
		},
		{
			name: "cancelled is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindCancelled, Op: testHeartbeatOp},
		},
		{
			name: "timeout is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindTimeout, Op: testHeartbeatOp},
		},
		{
			name: "store timeout is not lease loss",
			err:  &runstore.Error{Kind: domain.ErrorKindTimeout, Op: testHeartbeatOp},
		},
		{
			name: "store closed is not lease loss",
			err:  &runstore.Error{Kind: domain.ErrorKindStoreClosed, Op: testHeartbeatOp},
		},
		{
			name: "terminal run is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindTerminalImmutable, Op: testHeartbeatOp},
		},
		{
			name: "preflight lease-not-owned is not lease loss",
			err:  &domain.RunError{Kind: domain.ErrorKindLeaseNotOwned, Op: testHeartbeatOp},
		},
		{
			name: "context cancellation is not lease loss",
			err:  context.Canceled,
		},
		{
			name: "context deadline is not lease loss",
			err:  context.DeadlineExceeded,
		},
		{
			name: "unclassified error is not lease loss",
			err:  errors.New("daemon dial failed"),
		},
		{
			name: "message text is not a classification",
			err:  errors.New("lease expired: reclaimed by another holder"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLeaseLoss(tc.err); got != tc.want {
				t.Fatalf("isLeaseLoss(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
