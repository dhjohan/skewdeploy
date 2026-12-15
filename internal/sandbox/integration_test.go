package sandbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

var itestBackground = context.Background()

const (
	itestOSLinux   = "linux"
	itestArchAMD64 = "amd64"
	itestSleepCmd  = "sleep"
)

// This file is M3's real-Docker escape gate: compiled sandbox workloads
// are exercised against a real daemon — no egress by default, peer-only
// traffic on the internal bridge, no daemon socket inside the workload,
// read-only rootfs, unprivileged UID. It runs only where a daemon is
// reachable (Linux CI) and skips with a written reason elsewhere; CI
// runs it in the dedicated integration step and the repeated-core
// list, while the unit and race steps skip `Integration`.

// requireDockerRuntime returns a daemon-backed runtime or skips, exactly
// like the oci integration fixture (bounded ping inside construction).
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
// detached bounded context so a cancelled test still cleans up. Cleanup
// registration order is LIFO: register networks before containers so
// containers are removed first.
func removeOnCleanup(t *testing.T, rt oci.Runtime, id string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer cancel()
		_ = rt.Remove(ctx, id)
	})
}

func removeNetworkOnCleanup(t *testing.T, rt oci.Runtime, id string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer cancel()
		_ = rt.RemoveNetwork(ctx, id)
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

// compiledSpec compiles a valid sandbox spec with the given command and
// network, failing the test if the policy layer refuses.
func compiledSpec(t *testing.T, rt oci.Runtime, command []string, name string) oci.ContainerSpec {
	t.Helper()
	ctx, cancel := context.WithTimeout(itestBackground, time.Minute)
	defer cancel()
	resolved, err := rt.ResolveImage(ctx, "alpine:3.23", oci.Platform{OS: itestOSLinux, Arch: itestArchAMD64})
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil; chain: %s", err, errChain(err))
	}
	out, err := sandbox.Compile(sandbox.Spec{
		Image:            resolved.Reference,
		Name:             name,
		Command:          command,
		UID:              testUID,
		MemoryLimitBytes: 256 << 20,
		CPULimit:         1.0,
		PidsLimit:        128,
		ReadonlyRootfs:   true,
	})
	if err != nil {
		t.Fatalf("sandbox.Compile = %v, want nil", err)
	}
	return out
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

// expectExit runs a compiled spec to completion and returns its exit code.
func expectExit(t *testing.T, rt oci.Runtime, spec oci.ContainerSpec) int {
	t.Helper()
	c, err := rt.Create(itestBackground, spec)
	if err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	removeOnCleanup(t, rt, c.ID)
	if err := rt.Start(itestBackground, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	state := inspectUntil(t, rt, c.ID, func(s oci.State) bool { return s.Exited })
	return state.ExitCode
}

// TestSandboxNoEgressIntegration: with network none (the compile
// default), an outbound fetch cannot complete — the workload exits
// non-zero. Egress is absent by construction, not filtered.
func TestSandboxNoEgressIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)

	code := expectExit(t, rt, compiledSpec(t, rt,
		[]string{"wget", "-qO-", "--timeout=3", "https://example.com"},
		"skewdeploy-itest-noegress"))
	if code == 0 {
		t.Fatal("egress fetch exit = 0, want non-zero (network none must not reach the internet)")
	}
}

// TestSandboxInternalBridgePeerOnlyIntegration: on the per-run internal
// bridge a workload can reach its peer by name but still cannot egress.
func TestSandboxInternalBridgePeerOnlyIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	ctx := itestBackground

	net, err := rt.CreateNetwork(ctx, "skewdeploy-itest-bridge", oci.NetworkOptions{Internal: true})
	if err != nil {
		t.Fatalf("CreateNetwork = %v, want nil", err)
	}
	if !net.Internal {
		t.Fatal("created network Internal = false, want true (no egress route)")
	}
	removeNetworkOnCleanup(t, rt, net.ID)

	peerSpec := compiledSpec(t, rt, []string{itestSleepCmd, "30"}, "peer")
	peerSpec.Network = oci.NetworkBridge
	peerSpec.NetworkAttachment = net.Name
	peer, err := rt.Create(ctx, peerSpec)
	if err != nil {
		t.Fatalf("Create(peer) = %v, want nil", err)
	}
	removeOnCleanup(t, rt, peer.ID)
	if err := rt.Start(ctx, peer.ID); err != nil {
		t.Fatalf("Start(peer) = %v, want nil", err)
	}

	// Client exits 0 iff it can ping the peer by name AND the external
	// fetch fails. The until-loop absorbs peer startup ordering without
	// sleeping in the test itself.
	clientSpec := compiledSpec(t, rt, []string{"sh", "-c",
		`until ping -c1 -W1 peer >/dev/null 2>&1; do sleep 1; done; ` +
			`wget -qO- --timeout=3 https://example.com >/dev/null 2>&1; test $? -ne 0`},
		"client")
	clientSpec.Network = oci.NetworkBridge
	clientSpec.NetworkAttachment = net.Name
	code := expectExit(t, rt, clientSpec)
	if code != 0 {
		t.Fatalf("client exit = %d, want 0 (peer reachable on the bridge, egress blocked)", code)
	}
}

// TestSandboxHardeningIntegration: inside a compiled workload there is no
// daemon socket, the rootfs rejects writes, and the process runs as the
// unprivileged UID — each proven by an in-container exit code.
func TestSandboxHardeningIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)

	cases := map[string]struct {
		command  []string
		wantCode int
		name     string
	}{
		"no daemon socket": {[]string{"sh", "-c", "test ! -e /var/run/docker.sock"}, 0, "skewdeploy-itest-hardening-socket"},
		"read-only rootfs": {[]string{"sh", "-c", "touch /should-fail"}, 1, "skewdeploy-itest-hardening-rootfs"},
		"unprivileged uid": {[]string{"sh", "-c", `test "$(id -u)" = "1000"`}, 0, "skewdeploy-itest-hardening-uid"},
	}
	for name, tc := range cases {
		code := expectExit(t, rt, compiledSpec(t, rt, tc.command, tc.name))
		if code != tc.wantCode {
			t.Fatalf("%s: exit = %d, want %d", name, code, tc.wantCode)
		}
	}
}
