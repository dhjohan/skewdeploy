package oci_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

var testBackground = context.Background()

const testImageRef = "example.invalid/test@sha256:x"

const testVolumeID = "vol-1"

const testSleepCmd = "sleep"

const testBridgeName = "skewdeploy-run-bridge"

const testNetworkID = "net-1"

const testOSLinux = "linux"

const (
	testArchAMD64 = "amd64"
	testArchARM64 = "arm64"
	testCellName  = "cell-0"
)

// testPlatformAMD64 is the platform most fake tests resolve against.
var testPlatformAMD64 = oci.Platform{OS: testOSLinux, Arch: testArchAMD64}

// TestFakeLifecycle walks the whole container life through the fake and pins
// the recorded call order — the contract later tests build on.
func TestFakeLifecycle(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	platform := testPlatformAMD64

	resolved, err := f.ResolveImage(testBackground, "example.invalid/test:latest", platform)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil", err)
	}
	if err := resolved.Validate(); err != nil {
		t.Fatalf("Resolved.Validate = %v, want nil", err)
	}
	pulled, err := f.Pull(testBackground, "example.invalid/test:latest", platform)
	if err != nil {
		t.Fatalf("Pull = %v, want nil", err)
	}
	if pulled.Digest != resolved.Digest {
		t.Fatalf("pull digest %q != resolved digest %q", pulled.Digest, resolved.Digest)
	}

	c, err := f.Create(testBackground, oci.ContainerSpec{Image: resolved.Reference, Name: testCellName})
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if c.ID == "" || c.Name != testCellName {
		t.Fatalf("container = %+v, want an id and the spec name", c)
	}
	if err := f.Start(testBackground, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	state, err := f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if !state.Running || !state.Ready() {
		t.Fatalf("state = %+v, want running and ready", state)
	}
	if err := f.Stop(testBackground, c.ID, 0); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	state, err = f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect after stop = %v, want nil", err)
	}
	if state.Running || !state.Exited || state.Ready() {
		t.Fatalf("state after stop = %+v, want exited and not ready", state)
	}
	if err := f.Remove(testBackground, c.ID); err != nil {
		t.Fatalf("Remove = %v, want nil", err)
	}
	if _, err := f.Inspect(testBackground, c.ID); oci.KindOf(err) != oci.FailureKindInspectFailed {
		t.Fatalf("Inspect after remove kind = %q (%v), want INSPECT_FAILED", oci.KindOf(err), err)
	}

	wantCalls := []string{
		"resolve:example.invalid/test:latest",
		"pull:example.invalid/test:latest",
		"create:" + resolved.Reference,
		"start:" + c.ID,
		"inspect:" + c.ID,
		"stop:" + c.ID,
		"inspect:" + c.ID,
		"remove:" + c.ID,
		"inspect:" + c.ID,
	}
	if !slices.Equal(f.Calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", f.Calls, wantCalls)
	}
}

// TestFakeResolvesContainerByName pins the daemon-compatible identity rule:
// Inspect, Start, Stop, SetState, and Remove accept the create-time name as
// well as the generated id, and removing by name removes the canonical entry.
func TestFakeResolvesContainerByName(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()

	c, err := f.Create(testBackground, oci.ContainerSpec{Image: testImageRef, Name: testCellName})
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if err := f.Start(testBackground, testCellName); err != nil {
		t.Fatalf("Start by name = %v, want nil", err)
	}
	if state, err := f.Inspect(testBackground, testCellName); err != nil || !state.Running {
		t.Fatalf("Inspect by name = (%+v, %v), want running", state, err)
	}

	f.SetState(testCellName, oci.State{Exited: true, ExitCode: 7})
	state, err := f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect by id = %v, want nil", err)
	}
	if !state.Exited || state.ExitCode != 7 {
		t.Fatalf("state = %+v, want the name-addressed transition visible by id", state)
	}
	if err := f.Stop(testBackground, testCellName, 0); err != nil {
		t.Fatalf("Stop by name = %v, want nil", err)
	}
	if err := f.Remove(testBackground, testCellName); err != nil {
		t.Fatalf("Remove by name = %v, want nil", err)
	}
	for _, ref := range []string{testCellName, c.ID} {
		if _, err := f.Inspect(testBackground, ref); !oci.IsNotFound(err) {
			t.Fatalf("Inspect(%q) after remove = %v, want not-found", ref, err)
		}
	}
}

// TestFakeCreateValidatesSpec: an empty image or a negative bound is rejected
// INVALID_SPEC before any container exists.
func TestFakeCreateValidatesSpec(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	for name, spec := range map[string]oci.ContainerSpec{
		"empty image":     {},
		"negative memory": {Image: testImageRef, MemoryLimitBytes: -1},
		"negative cpu":    {Image: testImageRef, CPULimit: -0.5},
		"negative pids":   {Image: testImageRef, PidsLimit: -1},
		"empty arg":       {Image: testImageRef, Command: []string{testSleepCmd, ""}},
		"oversized arg":   {Image: testImageRef, Command: []string{strings.Repeat("y", 5000)}},
	} {
		if _, err := f.Create(testBackground, spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: kind = %q (%v), want INVALID_SPEC", name, oci.KindOf(err), err)
		}
	}
}

// TestFakeResolveOutcomes: empty digest is IMAGE_NOT_FOUND; a platform the
// fake does not carry is PLATFORM_MISMATCH; an unspecified platform matches
// anything.
func TestFakeResolveOutcomes(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	f.Resolved.Digest = ""
	if _, err := f.ResolveImage(testBackground, "example.invalid/missing:latest", oci.Platform{}); oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("kind = %q (%v), want IMAGE_NOT_FOUND", oci.KindOf(err), err)
	}

	f = oci.NewFakeRuntime()
	if _, err := f.ResolveImage(testBackground, "example.invalid/test:latest", oci.Platform{OS: testOSLinux, Arch: testArchARM64}); oci.KindOf(err) != oci.FailureKindPlatformMismatch {
		t.Fatalf("kind = %q (%v), want PLATFORM_MISMATCH", oci.KindOf(err), err)
	}
	if _, err := f.ResolveImage(testBackground, "example.invalid/test:latest", oci.Platform{}); err != nil {
		t.Fatalf("unspecified platform = %v, want nil", err)
	}
}

// TestFakeUnknownContainer: every lifecycle op on a missing container fails
// with its own kind, never a bare error.
func TestFakeUnknownContainer(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	if err := f.Start(testBackground, "ghost"); oci.KindOf(err) != oci.FailureKindStartFailed {
		t.Fatalf("Start kind = %q (%v), want START_FAILED", oci.KindOf(err), err)
	}
	if err := f.Stop(testBackground, "ghost", 0); oci.KindOf(err) != oci.FailureKindStopFailed {
		t.Fatalf("Stop kind = %q (%v), want STOP_FAILED", oci.KindOf(err), err)
	}
	if err := f.Remove(testBackground, "ghost"); oci.KindOf(err) != oci.FailureKindRemoveFailed {
		t.Fatalf("Remove kind = %q (%v), want REMOVE_FAILED", oci.KindOf(err), err)
	}
}

// TestFakeScriptedErrorIsReturnedVerbatim: a scripted error reaches the
// caller untouched, so adapter-mapping tests can script daemon failures.
func TestFakeScriptedErrorIsReturnedVerbatim(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	boom := errors.New("boom")
	f.StartErr = boom
	c, err := f.Create(testBackground, oci.ContainerSpec{Image: testImageRef})
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if err := f.Start(testBackground, c.ID); !errors.Is(err, boom) {
		t.Fatalf("Start = %v, want the scripted boom", err)
	}
}

// TestFakeSetStateDrivesOOM: a scripted OOM state is what Inspect reports,
// and Ready reports false.
func TestFakeSetStateDrivesOOM(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	c, err := f.Create(testBackground, oci.ContainerSpec{Image: testImageRef})
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	f.SetState(c.ID, oci.State{Exited: true, OOMKilled: true, ExitCode: 137})
	state, err := f.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if !state.OOMKilled || state.ExitCode != 137 || state.Ready() {
		t.Fatalf("state = %+v, want OOM-killed exit 137 and not ready", state)
	}
}

// TestFakeVolumeLifecycle: seeded volumes inspect and remove through the
// fake; absence is INSPECT_FAILED carrying the not-found cause.
func TestFakeVolumeLifecycle(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()
	f.SeedVolume(testVolumeID)

	v, err := f.InspectVolume(testBackground, testVolumeID)
	if err != nil {
		t.Fatalf("InspectVolume = %v, want nil", err)
	}
	if v.ID != testVolumeID || v.Name != testVolumeID {
		t.Fatalf("volume = %+v, want vol-1", v)
	}
	if err := f.RemoveVolume(testBackground, testVolumeID); err != nil {
		t.Fatalf("RemoveVolume = %v, want nil", err)
	}
	if _, err := f.InspectVolume(testBackground, testVolumeID); oci.KindOf(err) != oci.FailureKindInspectFailed {
		t.Fatalf("InspectVolume after remove kind = %q (%v), want INSPECT_FAILED", oci.KindOf(err), err)
	} else if !oci.IsNotFound(err) {
		t.Fatalf("InspectVolume after remove: IsNotFound = false (%v), want true (absence must be distinguishable)", err)
	}
	if err := f.RemoveVolume(testBackground, "ghost"); oci.KindOf(err) != oci.FailureKindRemoveFailed {
		t.Fatalf("RemoveVolume(ghost) kind = %q (%v), want REMOVE_FAILED", oci.KindOf(err), err)
	}
}

// TestFakeNetworkLifecycle: create/inspect/remove through the fake; absence
// is INSPECT_FAILED carrying the not-found cause.
func TestFakeNetworkLifecycle(t *testing.T) {
	t.Parallel()
	f := oci.NewFakeRuntime()

	n, err := f.CreateNetwork(testBackground, testBridgeName, oci.NetworkOptions{Internal: true})
	if err != nil {
		t.Fatalf("CreateNetwork = %v, want nil", err)
	}
	if n.ID == "" || n.Name != testBridgeName || !n.Internal {
		t.Fatalf("network = %+v, want id/name/internal", n)
	}
	got, err := f.InspectNetwork(testBackground, n.ID)
	if err != nil || !got.Internal {
		t.Fatalf("InspectNetwork = %+v, %v; want the internal network", got, err)
	}
	if err := f.RemoveNetwork(testBackground, n.ID); err != nil {
		t.Fatalf("RemoveNetwork = %v, want nil", err)
	}
	if _, err := f.InspectNetwork(testBackground, n.ID); !oci.IsNotFound(err) {
		t.Fatalf("InspectNetwork after remove IsNotFound = false (%v), want true", err)
	}
	if _, err := f.CreateNetwork(testBackground, "", oci.NetworkOptions{}); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("empty name kind = %q (%v), want INVALID_SPEC", oci.KindOf(err), err)
	}
}

// TestResolvedImageValidate pins the digest/platform shape checks.
func TestResolvedImageValidate(t *testing.T) {
	t.Parallel()
	valid := oci.ResolvedImage{
		Digest:   "sha256:" + strings.Repeat("ab", 32),
		Platform: oci.Platform{OS: testOSLinux, Arch: testArchARM64},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate(valid) = %v, want nil", err)
	}
	for name, bad := range map[string]oci.ResolvedImage{
		"short digest":   {Digest: "sha256:abc", Platform: valid.Platform},
		"non-hex digest": {Digest: "sha256:" + strings.Repeat("zz", 32), Platform: valid.Platform},
		"wrong algo":     {Digest: "md5:" + strings.Repeat("ab", 32), Platform: valid.Platform},
		"no digest":      {Platform: valid.Platform},
		"no os":          {Digest: valid.Digest, Platform: oci.Platform{Arch: testArchAMD64}},
		"no arch":        {Digest: valid.Digest, Platform: oci.Platform{OS: testOSLinux}},
	} {
		if err := bad.Validate(); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: kind = %q (%v), want INVALID_SPEC", name, oci.KindOf(err), err)
		}
	}
}
