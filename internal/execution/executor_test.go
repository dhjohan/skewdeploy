package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/execution"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

const (
	testRunID         = "run-0001-abcd"
	testContainerID   = "fake-container-1"
	testContainerName = "cell-0"
)

var testStart = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

// testClock is a manually advanced clock: deadline and duration
// assertions are driven by the gate, never by real time.
type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time          { return c.now }
func (c *testClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// recordLog is the Recorder fake: it captures every ledger resource
// and how many runtime calls had happened when the record was made,
// which is how the record-before-create ordering is proven.
type recordLog struct {
	rt            *oci.FakeRuntime
	err           error
	resources     []domain.LedgerResource
	runIDs        []string
	callsAtRecord []int
}

func (r *recordLog) record(_ context.Context, runID string, res domain.LedgerResource) error {
	r.resources = append(r.resources, res)
	r.runIDs = append(r.runIDs, runID)
	if r.rt != nil {
		r.callsAtRecord = append(r.callsAtRecord, len(r.rt.Calls))
	}
	return r.err
}

type harness struct {
	rt    *oci.FakeRuntime
	rec   *recordLog
	clock *testClock
	exec  *execution.Executor
}

func newHarness(t *testing.T, configure func(h *harness, opts *execution.Options)) *harness {
	t.Helper()
	h := &harness{
		rt:    oci.NewFakeRuntime(),
		clock: &testClock{now: testStart},
	}
	h.rec = &recordLog{rt: h.rt}
	opts := execution.Options{Now: h.clock.Now}
	if configure != nil {
		configure(h, &opts)
	}
	ex, err := execution.NewExecutor(h.rt, h.rec.record, opts)
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}
	h.exec = ex
	return h
}

// gateSetsState returns a poll gate that drives the fake container to
// state on the first wait.
func gateSetsState(h *harness, state oci.State) execution.PollGate {
	return func(_ context.Context) error {
		h.rt.SetState(testContainerID, state)
		return nil
	}
}

func validRequest() execution.Request {
	return execution.Request{
		RunID:   testRunID,
		Timeout: time.Minute,
		Spec: sandbox.Spec{
			Image:            "example.invalid/test@sha256:" + strings.Repeat("a", 64),
			Name:             testContainerName,
			Command:          []string{"sh", "-c", "true"},
			UID:              "1000:1000",
			MemoryLimitBytes: 256 << 20,
			CPULimit:         1.0,
			PidsLimit:        128,
			ReadonlyRootfs:   true,
		},
	}
}

func requireEvidence(t *testing.T, ev domain.ExecutionEvidence, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Execute error = %v, want nil (an attempted execution returns evidence)", err)
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("evidence does not validate: %v (%+v)", err, ev)
	}
}

func assertNoRemove(t *testing.T, rt *oci.FakeRuntime) {
	t.Helper()
	for _, call := range rt.Calls {
		if strings.HasPrefix(call, "remove:") {
			t.Fatalf("executor called %q; verified removal belongs to run close, never the executor (calls %v)", call, rt.Calls)
		}
	}
}

func assertCall(t *testing.T, rt *oci.FakeRuntime, want string) {
	t.Helper()
	for _, call := range rt.Calls {
		if call == want {
			return
		}
	}
	t.Fatalf("runtime calls %v do not contain %q", rt.Calls, want)
}

func TestExecutorCompletesZeroExit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = gateSetsState(h, oci.State{Exited: true, ExitCode: 0})
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)

	if ev.Outcome != domain.ExecutionOutcomeCompleted {
		t.Fatalf("outcome = %q, want COMPLETED", ev.Outcome)
	}
	if ev.ExitCode == nil || *ev.ExitCode != 0 {
		t.Fatalf("exit code = %v, want observed 0", ev.ExitCode)
	}
	if ev.RunID != testRunID || ev.ContainerName != testContainerName || ev.SchemaVersion != domain.ExecutionSchemaVersion {
		t.Fatalf("evidence identity = %+v, want the request's run/name/schema", ev)
	}
	if !strings.Contains(ev.Image, "@sha256:") {
		t.Fatalf("evidence image = %q, want the digest-pinned compiled image", ev.Image)
	}
	if ev.Failure != nil {
		t.Fatalf("failure = %+v, want nil on a clean completion", ev.Failure)
	}

	// Record-before-create: exactly one ledger entry, recorded while
	// the runtime had seen no calls at all.
	if len(h.rec.resources) != 1 {
		t.Fatalf("recorded resources = %d, want 1", len(h.rec.resources))
	}
	res := h.rec.resources[0]
	if res.Key != "container:"+testContainerName || res.Kind != "container" {
		t.Fatalf("recorded resource = %+v, want container:<name> of kind container", res)
	}
	if !res.CreatedAt.Equal(testStart) {
		t.Fatalf("recorded CreatedAt = %v, want the injected clock's instant", res.CreatedAt)
	}
	if h.rec.callsAtRecord[0] != 0 {
		t.Fatalf("record happened after %d runtime calls, want before create (0)", h.rec.callsAtRecord[0])
	}
	if h.rec.runIDs[0] != testRunID {
		t.Fatalf("recorded run id = %q, want %q", h.rec.runIDs[0], testRunID)
	}

	// Immediate inspect after start, then one more after the gate.
	wantCalls := []string{
		"create:" + validRequest().Spec.Image,
		"start:" + testContainerID,
		"inspect:" + testContainerID,
		"inspect:" + testContainerID,
	}
	if strings.Join(h.rt.Calls, ",") != strings.Join(wantCalls, ",") {
		t.Fatalf("runtime calls = %v, want %v", h.rt.Calls, wantCalls)
	}
	assertNoRemove(t, h.rt)
}

func TestExecutorNonzeroExit(t *testing.T) {
	t.Parallel()

	for _, code := range []int{1, 17, 137} {
		h := newHarness(t, func(h *harness, opts *execution.Options) {
			opts.Wait = gateSetsState(h, oci.State{Exited: true, ExitCode: code})
		})
		ev, err := h.exec.Execute(context.Background(), validRequest())
		requireEvidence(t, ev, err)
		if ev.Outcome != domain.ExecutionOutcomeNonzeroExit {
			t.Fatalf("exit %d: outcome = %q, want NONZERO_EXIT", code, ev.Outcome)
		}
		if ev.ExitCode == nil || *ev.ExitCode != code {
			t.Fatalf("exit %d: evidence exit = %v, want %d", code, ev.ExitCode, code)
		}
		assertNoRemove(t, h.rt)
	}
}

// TestExecutorOOMStateIsNonzeroExit: the daemon's OOMKilled flag is not
// reliably propagated (M2), so an OOM kill surfaces through the stable
// observable — the SIGKILL exit code — as a nonzero exit, never as a
// separate success-shaped outcome.
func TestExecutorOOMStateIsNonzeroExit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = gateSetsState(h, oci.State{Exited: true, ExitCode: 137, OOMKilled: true})
	})
	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeNonzeroExit || ev.ExitCode == nil || *ev.ExitCode != 137 {
		t.Fatalf("evidence = %+v, want NONZERO_EXIT with exit 137", ev)
	}
}

func TestExecutorCancelledStopsWithDetachedContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = func(_ context.Context) error {
			cancel()
			return nil
		}
	})

	ev, err := h.exec.Execute(ctx, validRequest())
	requireEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeCancelled {
		t.Fatalf("outcome = %q, want CANCELLED", ev.Outcome)
	}
	// The parent context is cancelled here: a Stop issued on it would
	// fail immediately in the fake exactly as it would against a real
	// daemon client. The stop succeeded (no failure attached), which
	// proves the detached cleanup context.
	assertCall(t, h.rt, "stop:"+testContainerID)
	if ev.Failure != nil {
		t.Fatalf("failure = %+v, want nil (detached stop should have succeeded)", ev.Failure)
	}
	assertNoRemove(t, h.rt)
}

func TestExecutorTimeoutStopsContainer(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = func(_ context.Context) error {
			h.clock.advance(2 * time.Minute)
			return nil
		}
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeTimedOut {
		t.Fatalf("outcome = %q, want TIMED_OUT", ev.Outcome)
	}
	assertCall(t, h.rt, "stop:"+testContainerID)
	if ev.Failure != nil {
		t.Fatalf("failure = %+v, want nil (stop succeeded)", ev.Failure)
	}
	assertNoRemove(t, h.rt)
}

func TestExecutorLeaseLostOutranksObservedExit(t *testing.T) {
	t.Parallel()

	leaseLost := make(chan error, 1)
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.LeaseLost = leaseLost
		opts.Wait = func(_ context.Context) error {
			leaseLost <- errors.New("lease reclaimed by another holder")
			h.rt.SetState(testContainerID, oci.State{Exited: true, ExitCode: 0})
			return nil
		}
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeHeartbeatLost {
		t.Fatalf("outcome = %q, want HEARTBEAT_LOST (lease loss outranks the exit observed in the same instant)", ev.Outcome)
	}
	assertCall(t, h.rt, "stop:"+testContainerID)
	assertNoRemove(t, h.rt)
}

func TestExecutorDaemonFailuresAreEvidence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		scrub     func(rt *oci.FakeRuntime)
		wantKind  string
		wantCalls []string
	}{
		{
			name: "create failed",
			scrub: func(rt *oci.FakeRuntime) {
				rt.CreateErr = &oci.Error{Kind: oci.FailureKindCreateFailed, Op: "oci create-container", Detail: "daemon refused creation"}
			},
			wantKind:  string(oci.FailureKindCreateFailed),
			wantCalls: []string{"create:" + validRequest().Spec.Image},
		},
		{
			name: "start failed",
			scrub: func(rt *oci.FakeRuntime) {
				rt.StartErr = &oci.Error{Kind: oci.FailureKindStartFailed, Op: "oci start-container", Detail: "daemon refused start"}
			},
			wantKind:  string(oci.FailureKindStartFailed),
			wantCalls: []string{"create:" + validRequest().Spec.Image, "start:" + testContainerID},
		},
		{
			name: "inspect failed",
			scrub: func(rt *oci.FakeRuntime) {
				rt.InspectErr = &oci.Error{Kind: oci.FailureKindInspectFailed, Op: "oci inspect-container", Detail: "daemon unreachable"}
			},
			wantKind: string(oci.FailureKindInspectFailed),
			wantCalls: []string{
				"create:" + validRequest().Spec.Image,
				"start:" + testContainerID,
				"inspect:" + testContainerID,
				"stop:" + testContainerID,
				"inspect:" + testContainerID,
			},
		},
	}

	for _, tc := range cases {
		h := newHarness(t, func(h *harness, opts *execution.Options) {
			tc.scrub(h.rt)
			opts.Wait = func(_ context.Context) error { return nil }
		})
		ev, err := h.exec.Execute(context.Background(), validRequest())
		requireEvidence(t, ev, err)
		if ev.Outcome != domain.ExecutionOutcomeInfrastructureError {
			t.Fatalf("%s: outcome = %q, want INFRASTRUCTURE_ERROR", tc.name, ev.Outcome)
		}
		if ev.Failure == nil || string(ev.Failure.Kind) != tc.wantKind {
			t.Fatalf("%s: failure = %+v, want kind %q", tc.name, ev.Failure, tc.wantKind)
		}
		if ev.ExitCode != nil && tc.name == "create failed" {
			t.Fatalf("%s: exit code = %v, want nil (never observed)", tc.name, *ev.ExitCode)
		}
		if strings.Join(h.rt.Calls, ",") != strings.Join(tc.wantCalls, ",") {
			t.Fatalf("%s: runtime calls = %v, want %v", tc.name, h.rt.Calls, tc.wantCalls)
		}
		assertNoRemove(t, h.rt)
	}
}

func TestExecutorStopFailureOnTimeoutKeepsOutcome(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		h.rt.StopErr = &oci.Error{Kind: oci.FailureKindStopFailed, Op: "oci stop-container", Detail: "daemon refused stop"}
		opts.Wait = func(_ context.Context) error {
			h.clock.advance(2 * time.Minute)
			return nil
		}
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.Outcome != domain.ExecutionOutcomeTimedOut {
		t.Fatalf("outcome = %q, want TIMED_OUT (a stop failure must not rewrite the timeout)", ev.Outcome)
	}
	if ev.Failure == nil || string(ev.Failure.Kind) != string(oci.FailureKindStopFailed) {
		t.Fatalf("failure = %+v, want kind STOP_FAILED recorded honestly", ev.Failure)
	}
}

func TestExecutorRecorderFailureAbortsBeforeDaemon(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("ledger write refused")
	h := newHarness(t, func(h *harness, _ *execution.Options) {
		h.rec.err = sentinel
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	if !errors.Is(err, sentinel) {
		t.Fatalf("Execute error = %v, want the recorder's refusal", err)
	}
	if ev.SchemaVersion != "" || ev.Outcome != "" {
		t.Fatalf("evidence = %+v, want zero value on a pre-execution refusal", ev)
	}
	if len(h.rt.Calls) != 0 {
		t.Fatalf("runtime calls = %v, want none (recording failed before create)", h.rt.Calls)
	}
}

func TestExecutorRefusesUncompilableSpecBeforeRecord(t *testing.T) {
	t.Parallel()

	mutations := map[string]func(*sandbox.Spec){
		"privileged":      func(s *sandbox.Spec) { s.Privileged = true },
		"unpinned image":  func(s *sandbox.Spec) { s.Image = "alpine:latest" },
		"writable rootfs": func(s *sandbox.Spec) { s.ReadonlyRootfs = false },
		"socket mount":    func(s *sandbox.Spec) { s.AllowSocketMount = true },
		"missing bounds":  func(s *sandbox.Spec) { s.MemoryLimitBytes = 0 },
	}
	for name, mutate := range mutations {
		h := newHarness(t, nil)
		req := validRequest()
		mutate(&req.Spec)
		if _, err := h.exec.Execute(context.Background(), req); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: error kind = %q (%v), want INVALID_SPEC from the sandbox policy layer", name, oci.KindOf(err), err)
		}
		if len(h.rec.resources) != 0 {
			t.Fatalf("%s: recorded %d resources, want none (policy refusal precedes recording)", name, len(h.rec.resources))
		}
		if len(h.rt.Calls) != 0 {
			t.Fatalf("%s: runtime calls = %v, want none", name, h.rt.Calls)
		}
	}
}

func TestExecutorPreExecutionRefusals(t *testing.T) {
	t.Parallel()

	cases := map[string]func(*execution.Request){
		"zero timeout":     func(r *execution.Request) { r.Timeout = 0 },
		"negative timeout": func(r *execution.Request) { r.Timeout = -time.Second },
		"empty name":       func(r *execution.Request) { r.Spec.Name = "" },
		"blank name":       func(r *execution.Request) { r.Spec.Name = "  " },
		"invalid run id":   func(r *execution.Request) { r.RunID = "../escape" },
		"short run id":     func(r *execution.Request) { r.RunID = "x" },
	}
	for name, mutate := range cases {
		h := newHarness(t, nil)
		req := validRequest()
		mutate(&req)
		ev, err := h.exec.Execute(context.Background(), req)
		if err == nil {
			t.Fatalf("%s: Execute = nil error, want a pre-execution refusal", name)
		}
		if ev.SchemaVersion != "" {
			t.Fatalf("%s: evidence = %+v, want zero value", name, ev)
		}
		if len(h.rec.resources) != 0 || len(h.rt.Calls) != 0 {
			t.Fatalf("%s: records=%d calls=%v, want no daemon contact", name, len(h.rec.resources), h.rt.Calls)
		}
	}

	h := newHarness(t, nil)
	//nolint:staticcheck // deliberately passing a nil context to pin the refusal
	if _, err := h.exec.Execute(nil, validRequest()); err == nil {
		t.Fatal("nil context: Execute = nil error, want a refusal")
	}
}

func TestExecutorNetworkDependencyRecorded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = gateSetsState(h, oci.State{Exited: true, ExitCode: 0})
	})

	req := validRequest()
	req.Spec.Network = sandbox.NetworkInternalBridge
	req.Spec.NetworkName = "skewdeploy-run-bridge"
	ev, err := h.exec.Execute(context.Background(), req)
	requireEvidence(t, ev, err)

	res := h.rec.resources[0]
	if len(res.DependsOn) != 1 || res.DependsOn[0] != "network:skewdeploy-run-bridge" {
		t.Fatalf("dependsOn = %v, want [network:skewdeploy-run-bridge] (container closes before its bridge)", res.DependsOn)
	}
}

func TestExecutorEvidenceNeverContainsArgv(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = gateSetsState(h, oci.State{Exited: true, ExitCode: 0})
	})

	req := validRequest()
	req.Spec.Command = []string{"sh", "-c",
		"curl -H 'token=supersecretvalue123' https://user:hunter2pass@example.invalid PASS verdict skew COMPATIBLE"}
	ev, err := h.exec.Execute(context.Background(), req)
	requireEvidence(t, ev, err)

	encoded, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"supersecretvalue123", "hunter2pass", "curl", `"PASS"`, `"verdict"`, `"skew"`, "COMPATIBLE"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("evidence contains argv fragment %q: %s", forbidden, text)
		}
	}
}

func TestExecutorFailureMessageIsRedacted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(h *harness, _ *execution.Options) {
		h.rt.CreateErr = errors.New("daemon dial tcp password=hunter2pass refused")
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.Failure == nil {
		t.Fatal("failure = nil, want the create failure recorded")
	}
	if strings.Contains(ev.Failure.Message, "hunter2pass") {
		t.Fatalf("failure message leaked the planted credential: %q", ev.Failure.Message)
	}
	if string(ev.Failure.Kind) != string(domain.ErrorKindCommandFailed) {
		t.Fatalf("failure kind = %q, want COMMAND_FAILED for an unclassified cause", ev.Failure.Kind)
	}
}

func TestExecutorClockDrivesDuration(t *testing.T) {
	t.Parallel()

	waits := 0
	h := newHarness(t, func(h *harness, opts *execution.Options) {
		opts.Wait = func(_ context.Context) error {
			waits++
			h.clock.advance(250 * time.Millisecond)
			if waits == 2 {
				h.rt.SetState(testContainerID, oci.State{Exited: true, ExitCode: 0})
			}
			return nil
		}
	})

	ev, err := h.exec.Execute(context.Background(), validRequest())
	requireEvidence(t, ev, err)
	if ev.DurationMillis != 500 {
		t.Fatalf("durationMillis = %d, want 500 (two gate-driven 250ms advances)", ev.DurationMillis)
	}
	if !ev.StartedAt.Equal(testStart) {
		t.Fatalf("startedAt = %v, want %v", ev.StartedAt, testStart)
	}
}

func TestNewExecutorRequiresRuntimeAndRecorder(t *testing.T) {
	t.Parallel()

	rt := oci.NewFakeRuntime()
	rec := (&recordLog{}).record

	cases := map[string]func() (*execution.Executor, error){
		"nil runtime":  func() (*execution.Executor, error) { return execution.NewExecutor(nil, rec, execution.Options{}) },
		"nil recorder": func() (*execution.Executor, error) { return execution.NewExecutor(rt, nil, execution.Options{}) },
		"negative poll": func() (*execution.Executor, error) {
			return execution.NewExecutor(rt, rec, execution.Options{PollInterval: -time.Second})
		},
		"negative grace": func() (*execution.Executor, error) {
			return execution.NewExecutor(rt, rec, execution.Options{StopGrace: -time.Second})
		},
	}
	for name, build := range cases {
		ex, err := build()
		if err == nil {
			t.Fatalf("%s: NewExecutor = nil error, want a refusal", name)
		}
		if ex != nil {
			t.Fatalf("%s: executor = %+v, want nil", name, ex)
		}
		var runErr *domain.RunError
		if !errors.As(err, &runErr) || runErr.Kind != domain.ErrorKindInvalidRecord {
			t.Fatalf("%s: error = %v, want classified INVALID_RECORD", name, err)
		}
	}

	ex, err := execution.NewExecutor(rt, rec, execution.Options{})
	if err != nil || ex == nil {
		t.Fatalf("valid construction = (%v, %v), want an executor and nil error", ex, err)
	}
}
