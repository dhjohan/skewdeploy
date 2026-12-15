package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/execution"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

var itestBackground = context.Background()

const (
	itestImage     = "alpine:3.23"
	itestOSLinux   = "linux"
	itestArchAMD64 = "amd64"
	itestUID       = "1000:1000"
)

// This file is M4 B1's real-Docker escape gate: hardened sandbox workloads
// are supervised through the executor against a real daemon, and the run's
// close verifier is the only path that removes them. It runs only where a
// daemon is reachable (Linux CI) and skips with a written reason elsewhere;
// CI runs it in the dedicated integration step, while the unit and race steps
// skip `Integration`.

// requireDockerRuntime returns a daemon-backed runtime or skips, exactly like
// the OCI and sandbox integration fixtures (bounded ping inside construction).
func requireDockerRuntime(t *testing.T) oci.Runtime {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt, err := oci.NewDockerRuntimeFromEnv(ctx)
	if err != nil {
		t.Skipf("a reachable Docker daemon is required for this integration fixture: %v", err)
	}
	return rt
}

// removeContainerOnCleanup is the fallback for a container the executor may
// have created but not cleaned up when an assertion fails midway. It is
// registered before each execution and addresses the container by name —
// the identity the ledger records — so it works even when no id was returned.
func removeContainerOnCleanup(t *testing.T, rt oci.Runtime, name string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if state, err := rt.Inspect(ctx, name); err == nil && !state.Exited {
			_ = rt.Stop(ctx, name, time.Second)
		}
		_ = rt.Remove(ctx, name)
	})
}

// inspectUntil polls container state on a ticker until pred holds or the
// bounded context expires. No sleeps: synchronization is channel-driven.
func inspectUntil(t *testing.T, rt oci.Runtime, id string, pred func(oci.State) bool) oci.State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for container %s state: %v", id, ctx.Err())
		case <-ticker.C:
		}
		state, err := rt.Inspect(ctx, id)
		if err != nil {
			t.Fatalf("Inspect(%s) = %v, want nil while polling; chain: %s", id, err, errChain(err))
		}
		if pred(state) {
			return state
		}
	}
}

// errChain renders the wrapped cause chain (bounded) for failure messages:
// the adapter deliberately hides daemon text from its own rendering, but an
// integration failure must show what the daemon actually said.
func errChain(err error) string {
	var parts []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		msg := e.Error()
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		parts = append(parts, msg)
	}
	return strings.Join(parts, " <- ")
}

// hardenedSpec is the minimum policy-valid sandbox description: digest-pinned
// image, unprivileged numeric uid, positive bounds, read-only rootfs, no
// network beyond the compile default.
func hardenedSpec(ref, name string, command []string) sandbox.Spec {
	return sandbox.Spec{
		Image:            ref,
		Name:             name,
		Command:          command,
		UID:              itestUID,
		MemoryLimitBytes: 256 << 20,
		CPULimit:         1.0,
		PidsLimit:        128,
		ReadonlyRootfs:   true,
	}
}

// runHardenedCommand executes one command, validating its evidence. Evidence
// and error are both checked: an attempted execution must always return
// evidence with a nil error (ADR 0012).
func runHardenedCommand(t *testing.T, rt oci.Runtime, ex *execution.Executor, req execution.Request) domain.ExecutionEvidence {
	t.Helper()
	removeContainerOnCleanup(t, rt, req.Spec.Name)
	ev, err := ex.Execute(itestBackground, req)
	if err != nil {
		t.Fatalf("Execute(%s) = %v, want evidence and nil error", req.Spec.Name, err)
	}
	if err := ev.Validate(); err != nil {
		t.Fatalf("Execute(%s) evidence does not validate: %v (%+v)", req.Spec.Name, err, ev)
	}
	return ev
}

func requireObservedExit(t *testing.T, ev domain.ExecutionEvidence, want domain.ExecutionOutcome, code int) {
	t.Helper()
	if ev.Outcome != want {
		t.Fatalf("%s: outcome = %q, want %q", ev.ContainerName, ev.Outcome, want)
	}
	if ev.ExitCode == nil || *ev.ExitCode != code {
		t.Fatalf("%s: exit code = %v, want %d", ev.ContainerName, ev.ExitCode, code)
	}
	if ev.Failure != nil {
		t.Fatalf("%s: failure = %+v, want nil for a clean observation", ev.ContainerName, ev.Failure)
	}
}

func countRunEvents(events []domain.RunEvent, typ domain.RunEventType) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// TestExecutionHardenedCommandsIntegration proves the full supervised path
// against a real daemon: one run, one image resolution, three hardened
// commands (zero exit, nonzero exit, timeout), then one verified close that
// removes every recorded container.
func TestExecutionHardenedCommandsIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)

	ctx, cancel := context.WithTimeout(itestBackground, 5*time.Minute)
	defer cancel()

	resolved, err := rt.ResolveImage(ctx, itestImage, oci.Platform{OS: itestOSLinux, Arch: itestArchAMD64})
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	if err := resolved.Validate(); err != nil {
		t.Fatalf("resolved image does not validate: %v", err)
	}

	m, err := run.OpenManager(t.TempDir(), run.Options{
		LeaseTTL:      10 * time.Minute,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	if err != nil {
		t.Fatalf("OpenManager = %v, want nil", err)
	}
	t.Cleanup(func() {
		storeCtx, storeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer storeCancel()
		_ = m.CloseStore(storeCtx)
	})
	if _, err := m.Create(ctx, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(ctx, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}

	ex, err := execution.NewExecutor(rt, m.RecordResource, execution.Options{})
	if err != nil {
		t.Fatalf("NewExecutor = %v, want nil", err)
	}

	completed := runHardenedCommand(t, rt, ex, execution.Request{
		RunID: testRunID,
		Spec: hardenedSpec(resolved.Reference, "skewdeploy-itest-exec-complete",
			[]string{"sh", "-c", "exit 0"}),
		Timeout: time.Minute,
	})
	requireObservedExit(t, completed, domain.ExecutionOutcomeCompleted, 0)

	nonzero := runHardenedCommand(t, rt, ex, execution.Request{
		RunID: testRunID,
		Spec: hardenedSpec(resolved.Reference, "skewdeploy-itest-exec-nonzero",
			[]string{"sh", "-c", "exit 17"}),
		Timeout: time.Minute,
	})
	requireObservedExit(t, nonzero, domain.ExecutionOutcomeNonzeroExit, 17)

	timedOut := runHardenedCommand(t, rt, ex, execution.Request{
		RunID: testRunID,
		Spec: hardenedSpec(resolved.Reference, "skewdeploy-itest-exec-timeout",
			[]string{"sleep", "30"}),
		Timeout: 2 * time.Second,
	})
	if timedOut.Outcome != domain.ExecutionOutcomeTimedOut {
		t.Fatalf("%s: outcome = %q, want TIMED_OUT", timedOut.ContainerName, timedOut.Outcome)
	}
	if timedOut.Failure != nil {
		t.Fatalf("%s: failure = %+v, want nil (the executor's stop succeeded)", timedOut.ContainerName, timedOut.Failure)
	}
	// Daemon signal propagation is not stable enough to assert an exit code
	// or OOMKilled here. The stable claim is that the executor stopped the
	// container and it was subsequently observed exited.
	state := inspectUntil(t, rt, timedOut.ContainerName, func(s oci.State) bool { return s.Exited })
	if !state.Exited {
		t.Fatalf("%s: state = %+v, want exited after the executor's stop", timedOut.ContainerName, state)
	}

	closeCtx, closeCancel := context.WithTimeout(itestBackground, 2*time.Minute)
	defer closeCancel()
	closed, err := m.Close(closeCtx, testRunID, domain.RunOutcomeCompleted, "hardened commands completed")
	if err != nil {
		t.Fatalf("Close = %v, want nil; chain: %s", err, errChain(err))
	}
	if closed.Status != domain.RunStatusCompleted || closed.Terminal == nil ||
		closed.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("closed record = %+v, want COMPLETED terminal outcome", closed)
	}

	for _, name := range []string{completed.ContainerName, nonzero.ContainerName, timedOut.ContainerName} {
		if _, err := rt.Inspect(closeCtx, name); !oci.IsNotFound(err) {
			t.Fatalf("Inspect(%q) after close = %v, want not-found; chain: %s", name, err, errChain(err))
		}
	}

	insp, err := m.Inspect(closeCtx, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceRemove); got != 3 {
		t.Fatalf("verified-removal events = %d, want 3", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("close-failed events = %d, want 0", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want 1", got)
	}
	if insp.Report.Terminal == nil || insp.Report.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("inspected terminal = %+v, want the explicit COMPLETED close request", insp.Report.Terminal)
	}
}
