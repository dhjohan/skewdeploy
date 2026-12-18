package oci_test

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

// This file is M2's real-Docker gate: it runs only where a daemon is
// reachable (Linux CI), and skips with a written reason elsewhere — the
// same environment-prerequisite pattern as the git integration fixtures.
// Every created container is removed via cleanup, even on failure.
// CI runs this suite only in the dedicated "OCI integration tests" step
// (go test ./internal/oci -run Integration); the general unit-test step
// skips these tests with -skip Integration.

// requireDockerRuntime returns a daemon-backed runtime or skips the test.
// The ping inside construction is the availability check: no daemon, no
// integration test — never a silent pass.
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

// removeOnCleanup force-removes a container when the test ends, on a
// detached bounded context so a cancelled test still cleans up.
func removeOnCleanup(t *testing.T, rt oci.Runtime, id string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer cancel()
		_ = rt.Remove(ctx, id)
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

var integrationPlatform = oci.Platform{OS: testOSLinux, Arch: testArchAMD64}

// TestDockerLifecycleIntegration walks the full real lifecycle: resolve a
// pinned digest, create, start, observe running, stop, observe exited,
// remove, observe absence.
func TestDockerLifecycleIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	ctx := testBackground

	resolved, err := rt.ResolveImage(ctx, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	if err := resolved.Validate(); err != nil {
		t.Fatalf("Resolved.Validate = %v, want nil", err)
	}

	c, err := rt.Create(ctx, oci.ContainerSpec{
		Image:   resolved.Reference,
		Name:    "skewdeploy-itest-lifecycle",
		Command: []string{testSleepCmd, "30"},
	})
	if err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	removeOnCleanup(t, rt, c.ID)

	if err := rt.Start(ctx, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	state := inspectUntil(t, rt, c.ID, func(s oci.State) bool { return s.Ready() })
	if !state.Running {
		t.Fatalf("state = %+v, want running", state)
	}

	if err := rt.Stop(ctx, c.ID, 5*time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil; chain: %s", err, errChain(err))
	}
	state = inspectUntil(t, rt, c.ID, func(s oci.State) bool { return s.Exited })
	if state.Running {
		t.Fatalf("state = %+v, want exited after stop", state)
	}

	if err := rt.Remove(ctx, c.ID); err != nil {
		t.Fatalf("Remove = %v, want nil; chain: %s", err, errChain(err))
	}
	if _, err := rt.Inspect(ctx, c.ID); !oci.IsNotFound(err) {
		t.Fatalf("Inspect after remove = %v, want not-found; chain: %s", err, errChain(err))
	}
}

// TestDockerOOMKilledIntegration: a container that allocates past its memory
// limit is killed by the kernel (SIGKILL, exit 137). The exit code is the
// stable observable: the OOMKilled flag is not reliably propagated on all
// container runtimes (observed false on ubuntu-latest's daemon), so it is
// logged, not asserted.
func TestDockerOOMKilledIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	ctx := testBackground

	resolved, err := rt.ResolveImage(ctx, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}

	c, err := rt.Create(ctx, oci.ContainerSpec{
		Image:            resolved.Reference,
		Name:             "skewdeploy-itest-oom",
		MemoryLimitBytes: 64 << 20,
		Command: []string{"sh", "-c",
			`awk 'BEGIN{s=""; while(length(s)<300000000) s=s s "x"; print length(s)}'`},
	})
	if err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	removeOnCleanup(t, rt, c.ID)

	if err := rt.Start(ctx, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	state := inspectUntil(t, rt, c.ID, func(s oci.State) bool { return s.Exited })
	// Assert the stable observable: killed by SIGKILL. The OOMKilled flag is
	// not reliably propagated on all setups, so it is logged, not asserted.
	if state.ExitCode != 137 {
		t.Fatalf("exit code = %d, want 137 (SIGKILL from the OOM killer); state = %+v", state.ExitCode, state)
	}
	if !state.OOMKilled {
		t.Logf("note: daemon did not report OOMKilled (exit 137 via SIGKILL observed)")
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

// probeGreeting is what the listener container sends on the connection. The
// probe asserts the exact bytes arrive host-side, so the check proves a
// container-to-host payload flowed over the internal bridge, not just that a
// SYN was answered.
const probeGreeting = "skewdeploy-bridge-probe"

// TestInternalBridgeHostConnectivityIntegration is ADR 0013's transport probe.
// It creates an internal (no-egress) bridge, starts a listener container
// attached to it, reads the container's address from Inspect, and dials that
// address directly from this host process — the exact reachability M5's
// pgx transport depends on. No port is published. If this fails on Linux CI,
// the ADR's provisional transport decision is disproved and must be amended
// before the database service is written; publishing a host port is not the
// fallback.
func TestInternalBridgeHostConnectivityIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	ctx := testBackground

	// Fixture names must be unique across every package in the real-Docker
	// step: go test runs those packages concurrently against one daemon, so a
	// name shared with another fixture fails at creation ("network ... already
	// exists") instead of probing anything.
	const (
		networkName   = "skewdeploy-itest-hostdial-net"
		containerName = "skewdeploy-itest-hostdial"
		listenPort    = "5432"
	)
	network, err := rt.CreateNetwork(ctx, networkName, oci.NetworkOptions{
		Internal: true,
		Labels:   map[string]string{"skewdeploy.role": "integration-fixture"},
	})
	if err != nil {
		t.Fatalf("CreateNetwork = %v, want nil; chain: %s", err, errChain(err))
	}
	if !network.Internal {
		t.Fatalf("network = %+v, want the internal no-egress bridge", network)
	}
	// Registered before the container cleanup, so it runs after it: Docker
	// refuses to remove a network that still has a container attached.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer cancel()
		_ = rt.RemoveNetwork(cleanupCtx, network.ID)
	})

	resolved, err := rt.ResolveImage(ctx, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	c, err := rt.Create(ctx, oci.ContainerSpec{
		Image:             resolved.Reference,
		Name:              containerName,
		Command:           []string{"sh", "-c", "printf '" + probeGreeting + "' | nc -l -p " + listenPort},
		Network:           oci.NetworkBridge,
		NetworkAttachment: networkName,
	})
	if err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	removeOnCleanup(t, rt, c.ID)
	if err := rt.Start(ctx, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}

	state := inspectUntil(t, rt, c.ID, func(s oci.State) bool {
		return s.Running && s.NetworkAddress != ""
	})
	address := net.JoinHostPort(state.NetworkAddress, listenPort)
	conn := dialUntil(t, address)
	t.Cleanup(func() { _ = conn.Close() })

	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline = %v, want nil", err)
	}
	buf := make([]byte, len(probeGreeting))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("reading the probe greeting from %s = %v, want the container payload host-side; chain: %s",
			address, err, errChain(err))
	}
	if string(buf) != probeGreeting {
		t.Fatalf("greeting = %q, want %q", buf, probeGreeting)
	}
}

// dialUntil retries a host-side TCP dial on a ticker until it connects or the
// bounded context expires. Retries are expected: the listener needs a moment
// after the container reports running.
func dialUntil(t *testing.T, address string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		dialer := net.Dialer{Timeout: 2 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			return conn
		}
		lastErr = err
		select {
		case <-ctx.Done():
			t.Fatalf("timed out dialing %s from the host: %v (last error: %v)", address, ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

// TestDockerResolvePinsCanonicalReferenceIntegration: resolution returns a
// canonical digest-pinned reference that passes validation, and a pull of the
// pinned reference yields the same digest — the exact contract the sandbox,
// evidence, and ledger layers rely on.
func TestDockerResolvePinsCanonicalReferenceIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	ctx := testBackground

	resolved, err := rt.ResolveImage(ctx, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	if err := resolved.Validate(); err != nil {
		t.Fatalf("Resolved.Validate = %v, want nil", err)
	}
	if !oci.IsPinnedImageReference(resolved.Reference) {
		t.Fatalf("reference = %q, want a canonical digest-pinned reference", resolved.Reference)
	}
	if want := "docker.io/library/alpine@" + resolved.Digest; resolved.Reference != want {
		t.Fatalf("reference = %q, want %q", resolved.Reference, want)
	}
	pulled, err := rt.Pull(ctx, resolved.Reference, integrationPlatform)
	if err != nil {
		t.Fatalf("Pull(pinned) = %v, want nil; chain: %s", err, errChain(err))
	}
	if pulled.Digest != resolved.Digest {
		t.Fatalf("pulled digest = %q, want the resolved digest %q", pulled.Digest, resolved.Digest)
	}
}

// TestDockerImageNotFoundIntegration: resolving a reference that does not
// exist is IMAGE_NOT_FOUND through the real client.
func TestDockerImageNotFoundIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)

	_, err := rt.ResolveImage(testBackground,
		"docker.io/library/skewdeploy-definitely-missing-integration-fixture:doesnotexist",
		integrationPlatform)
	if oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("kind = %q (%v), want IMAGE_NOT_FOUND; chain: %s", oci.KindOf(err), err, errChain(err))
	}
}

// TestDockerDoubleResolutionStableIntegration: two resolutions of the same
// reference in one process agree on digest and pinned reference.
func TestDockerDoubleResolutionStableIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)

	first, err := rt.ResolveImage(testBackground, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("first ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	second, err := rt.ResolveImage(testBackground, "alpine:3.23", integrationPlatform)
	if err != nil {
		t.Fatalf("second ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	if first.Digest != second.Digest || first.Reference != second.Reference {
		t.Fatalf("resolutions disagree: %+v vs %+v", first, second)
	}
}
