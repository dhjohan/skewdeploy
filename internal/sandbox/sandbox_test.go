package sandbox_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

const testUID = "1000:1000"

// validSpec is the policy-passing baseline every mutation is derived from.
func validSpec() sandbox.Spec {
	return sandbox.Spec{
		Image:            "docker.io/library/alpine@sha256:" + strings.Repeat("a", 64),
		Name:             "cell-0",
		UID:              testUID,
		MemoryLimitBytes: 256 << 20,
		CPULimit:         1.0,
		PidsLimit:        128,
		ReadonlyRootfs:   true,
	}
}

// TestCompileEmitsLockedSpec: the compiled shape is exactly the policy
// minimum — cap-drop ALL, no-new-privileges, read-only rootfs, numeric UID,
// no binds, network none by default, bounds carried through.
func TestCompileEmitsLockedSpec(t *testing.T) {
	t.Parallel()
	out, err := sandbox.Compile(validSpec())
	if err != nil {
		t.Fatalf("Compile = %v, want nil", err)
	}
	if out.Image != validSpec().Image || out.Name != "cell-0" {
		t.Fatalf("compiled identity = %q/%q, want the spec's image and name", out.Image, out.Name)
	}
	if out.UID != testUID || !out.ReadonlyRootfs || !out.NoNewPrivileges {
		t.Fatalf("hardening = uid=%q readonly=%v nonewpriv=%v, want 1000:1000/true/true", out.UID, out.ReadonlyRootfs, out.NoNewPrivileges)
	}
	if !slices.Equal(out.CapDrop, []string{"ALL"}) {
		t.Fatalf("capdrop = %v, want [ALL]", out.CapDrop)
	}
	if len(out.Binds) != 0 {
		t.Fatalf("binds = %v, want none", out.Binds)
	}
	if out.Network != oci.NetworkNone || out.NetworkAttachment != "" {
		t.Fatalf("network = %q %q, want none", out.Network, out.NetworkAttachment)
	}
	if out.MemoryLimitBytes != 256<<20 || out.CPULimit != 1.0 || out.PidsLimit != 128 {
		t.Fatalf("bounds = %d/%v/%d, want the spec's", out.MemoryLimitBytes, out.CPULimit, out.PidsLimit)
	}
	if err := out.Validate(); err != nil {
		t.Fatalf("compiled spec does not validate at the runtime layer: %v", err)
	}
}

// TestCompileInternalBridge: the internal-bridge attachment compiles to the
// named bridge; network none refuses a stray bridge name.
func TestCompileInternalBridge(t *testing.T) {
	t.Parallel()
	spec := validSpec()
	spec.Network = sandbox.NetworkInternalBridge
	spec.NetworkName = "skewdeploy-run-bridge"
	out, err := sandbox.Compile(spec)
	if err != nil {
		t.Fatalf("Compile = %v, want nil", err)
	}
	if out.Network != oci.NetworkBridge || out.NetworkAttachment != "skewdeploy-run-bridge" {
		t.Fatalf("network = %q %q, want bridge/skewdeploy-run-bridge", out.Network, out.NetworkAttachment)
	}

	spec.NetworkName = ""
	if _, err := sandbox.Compile(spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("bridge without name kind = %q (%v), want INVALID_SPEC", oci.KindOf(err), err)
	}
	spec.Network = sandbox.NetworkNone
	spec.NetworkName = "should-not-be-here"
	if _, err := sandbox.Compile(spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("none with bridge name kind = %q (%v), want INVALID_SPEC", oci.KindOf(err), err)
	}
}

// TestPolicyMutationsAreRefused is the M3 gate: each row takes the valid
// baseline and weakens exactly one hardening input. Every mutation must be
// refused INVALID_SPEC before compile — a weaker spec can never reach the
// runtime. (Each row is also a falsification probe: if a rule is deleted,
// its row fails.)
func TestPolicyMutationsAreRefused(t *testing.T) {
	t.Parallel()
	mutations := map[string]func(*sandbox.Spec){
		"unpinned image":          func(s *sandbox.Spec) { s.Image = "alpine:latest" },
		"missing image":           func(s *sandbox.Spec) { s.Image = "" },
		"tagged digest image":     func(s *sandbox.Spec) { s.Image = "docker.io/library/alpine:latest@sha256:" + strings.Repeat("a", 64) },
		"short digest image":      func(s *sandbox.Spec) { s.Image = "docker.io/library/alpine@sha256:abc" },
		"uppercase hex digest":    func(s *sandbox.Spec) { s.Image = "docker.io/library/alpine@sha256:" + strings.Repeat("A", 64) },
		"uppercase repo":          func(s *sandbox.Spec) { s.Image = "docker.io/library/Alpine@sha256:" + strings.Repeat("a", 64) },
		"non-canonical docker.io": func(s *sandbox.Spec) { s.Image = "docker.io/alpine@sha256:" + strings.Repeat("a", 64) },
		"unnormalized short name": func(s *sandbox.Spec) { s.Image = "alpine@sha256:" + strings.Repeat("a", 64) },
		"trailing newline image":  func(s *sandbox.Spec) { s.Image = "docker.io/library/alpine@sha256:" + strings.Repeat("a", 64) + "\n" },
		"sha512 digest image":     func(s *sandbox.Spec) { s.Image = "docker.io/library/alpine@sha512:" + strings.Repeat("a", 128) },
		"missing uid":             func(s *sandbox.Spec) { s.UID = "" },
		"root uid":                func(s *sandbox.Spec) { s.UID = "0" },
		"root uid with gid":       func(s *sandbox.Spec) { s.UID = "0:0" },
		"named user":              func(s *sandbox.Spec) { s.UID = "root" },
		"zero memory":             func(s *sandbox.Spec) { s.MemoryLimitBytes = 0 },
		"zero cpu":                func(s *sandbox.Spec) { s.CPULimit = 0 },
		"zero pids":               func(s *sandbox.Spec) { s.PidsLimit = 0 },
		"negative memory":         func(s *sandbox.Spec) { s.MemoryLimitBytes = -1 },
		"writable rootfs":         func(s *sandbox.Spec) { s.ReadonlyRootfs = false },
		"host bind":               func(s *sandbox.Spec) { s.Binds = []string{"/etc/hosts:/etc/hosts:ro"} },
		"allow host bind request": func(s *sandbox.Spec) { s.AllowHostBind = true },
		"allow socket mount":      func(s *sandbox.Spec) { s.AllowSocketMount = true },
		"privileged":              func(s *sandbox.Spec) { s.Privileged = true },
		"empty command arg":       func(s *sandbox.Spec) { s.Command = []string{"sh", ""} },
		"unknown network":         func(s *sandbox.Spec) { s.Network = "host" },
	}
	for name, mutate := range mutations {
		spec := validSpec()
		mutate(&spec)
		if _, err := sandbox.Compile(spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: kind = %q (%v), want INVALID_SPEC (policy mutation must be refused)", name, oci.KindOf(err), err)
		}
	}
}

// TestValidSpecPasses is the control for the mutation table: the baseline
// itself compiles, as does a pinned reference on a non-Docker-Hub registry
// (explicit port, multiple path components).
func TestValidSpecPasses(t *testing.T) {
	t.Parallel()
	if _, err := sandbox.Compile(validSpec()); err != nil {
		t.Fatalf("Compile(valid) = %v, want nil", err)
	}
	spec := validSpec()
	spec.Image = "localhost:5000/team/app@sha256:" + strings.Repeat("b", 64)
	if _, err := sandbox.Compile(spec); err != nil {
		t.Fatalf("Compile(localhost-pinned) = %v, want nil", err)
	}
}
