package oci_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Test digests: valid sha256 hex of the right length.
const (
	testDigestA = "sha256:" + "aaaaaaaa" + "aaaaaaaa" + "aaaaaaaa" + "aaaaaaaa" +
		"aaaaaaaa" + "aaaaaaaa" + "aaaaaaaa" + "aaaaaaaa"
	testDigestB = "sha256:" + "bbbbbbbb" + "bbbbbbbb" + "bbbbbbbb" + "bbbbbbbb" +
		"bbbbbbbb" + "bbbbbbbb" + "bbbbbbbb" + "bbbbbbbb"
	testDigestI = "sha256:" + "11111111" + "11111111" + "11111111" + "11111111" +
		"11111111" + "11111111" + "11111111" + "11111111"
)

var testPlatformARM64 = oci.Platform{OS: testOSLinux, Arch: testArchARM64}

// distOutcome is one scripted DistributionInspect reply.
type distOutcome struct {
	res client.DistributionInspectResult
	err error
}

// fakeDockerClient scripts the SDK surface the adapter uses. It records
// every call name so tests can assert ordering and pre-contact validation.
type fakeDockerClient struct {
	mu    sync.Mutex
	calls []string

	pingErr error

	distQueue  []distOutcome
	pullErr    error
	pullWait   error
	pullRef    string
	pullOpts   *client.ImagePullOptions
	inspectImg client.ImageInspectResult
	inspectErr error

	createOpts client.ContainerCreateOptions
	createErr  error
	createID   string

	startErr   error
	inspectOut client.ContainerInspectResult
	inspectCEr error

	stopErr  error
	stopOpts client.ContainerStopOptions

	removeErr  error
	removeOpts client.ContainerRemoveOptions

	volumeOut        client.VolumeInspectResult
	volumeInspectErr error
	volumeRemoveErr  error
	volumeRemoveOpts client.VolumeRemoveOptions

	networkCreateErr error
	networkCreateID  string
	networkCreateOpt client.NetworkCreateOptions
	networkOut       client.NetworkInspectResult
	networkInspectEr error
	networkRemoveErr error
}

func (f *fakeDockerClient) record(name string) { f.calls = append(f.calls, name) }

func (f *fakeDockerClient) Ping(_ context.Context, _ client.PingOptions) (client.PingResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("ping")
	return client.PingResult{}, f.pingErr
}

func (f *fakeDockerClient) DistributionInspect(_ context.Context, _ string, _ client.DistributionInspectOptions) (client.DistributionInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("distribution")
	if len(f.distQueue) == 0 {
		return client.DistributionInspectResult{}, errors.New("fake: no scripted distribution outcome")
	}
	out := f.distQueue[0]
	f.distQueue = f.distQueue[1:]
	return out.res, out.err
}

type fakePullResponse struct {
	client.ImagePullResponse
	waitErr error
}

func (f *fakePullResponse) Wait(context.Context) error { return f.waitErr }
func (f *fakePullResponse) Close() error               { return nil }
func (f *fakePullResponse) Read([]byte) (int, error)   { return 0, io.EOF }

func (f *fakeDockerClient) ImagePull(_ context.Context, ref string, options client.ImagePullOptions) (client.ImagePullResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("pull")
	f.pullRef = ref
	opts := options
	f.pullOpts = &opts
	if f.pullErr != nil {
		return nil, f.pullErr
	}
	return &fakePullResponse{waitErr: f.pullWait}, nil
}

func (f *fakeDockerClient) ImageInspect(_ context.Context, _ string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("image-inspect")
	return f.inspectImg, f.inspectErr
}

func (f *fakeDockerClient) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create")
	f.createOpts = options
	if f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	return client.ContainerCreateResult{ID: f.createID}, nil
}

func (f *fakeDockerClient) ContainerStart(_ context.Context, _ string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start")
	return client.ContainerStartResult{}, f.startErr
}

func (f *fakeDockerClient) ContainerInspect(_ context.Context, _ string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect")
	return f.inspectOut, f.inspectCEr
}

func (f *fakeDockerClient) ContainerStop(_ context.Context, _ string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("stop")
	f.stopOpts = options
	return client.ContainerStopResult{}, f.stopErr
}

func (f *fakeDockerClient) ContainerRemove(_ context.Context, _ string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove")
	f.removeOpts = options
	return client.ContainerRemoveResult{}, f.removeErr
}

func (f *fakeDockerClient) NetworkCreate(_ context.Context, _ string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("network-create")
	f.networkCreateOpt = options
	if f.networkCreateErr != nil {
		return client.NetworkCreateResult{}, f.networkCreateErr
	}
	return client.NetworkCreateResult{ID: f.networkCreateID}, nil
}

func (f *fakeDockerClient) NetworkInspect(_ context.Context, _ string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("network-inspect")
	return f.networkOut, f.networkInspectEr
}

func (f *fakeDockerClient) NetworkRemove(_ context.Context, _ string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("network-remove")
	return client.NetworkRemoveResult{}, f.networkRemoveErr
}

func (f *fakeDockerClient) VolumeInspect(_ context.Context, _ string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("volume-inspect")
	return f.volumeOut, f.volumeInspectErr
}

func (f *fakeDockerClient) VolumeRemove(_ context.Context, _ string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("volume-remove")
	f.volumeRemoveOpts = options
	return client.VolumeRemoveResult{}, f.volumeRemoveErr
}

// manifestResult builds a single-manifest distribution reply.
func manifestResult(digest string, platform oci.Platform) client.DistributionInspectResult {
	p := ocispec.Platform{OS: platform.OS, Architecture: platform.Arch, Variant: platform.Variant}
	return client.DistributionInspectResult{DistributionInspect: registry.DistributionInspect{
		Descriptor: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    godigest.Digest(digest),
			Platform:  &p,
		},
		Platforms: []ocispec.Platform{p},
	}}
}

// indexResult builds a multi-arch index reply listing both test platforms.
// Every index in these tests resolves through the same index digest, so it is
// fixed here rather than parameterized.
func indexResult() client.DistributionInspectResult {
	return client.DistributionInspectResult{DistributionInspect: registry.DistributionInspect{
		Descriptor: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageIndex,
			Digest:    godigest.Digest(testDigestI),
		},
		Platforms: []ocispec.Platform{
			{OS: testOSLinux, Architecture: testArchAMD64},
			{OS: testOSLinux, Architecture: testArchARM64},
		},
	}}
}

// TestDockerResolveSingleManifest: two identical reads pin the digest; the
// reference is the canonical name@digest form.
func TestDockerResolveSingleManifest(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{distQueue: []distOutcome{
		{res: manifestResult(testDigestA, testPlatformAMD64)},
		{res: manifestResult(testDigestA, testPlatformAMD64)},
	}}
	r := oci.NewDockerRuntime(fake)

	got, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformAMD64)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil", err)
	}
	if got.Digest != testDigestA {
		t.Fatalf("digest = %q, want %q", got.Digest, testDigestA)
	}
	if got.Reference != "docker.io/library/alpine@"+testDigestA {
		t.Fatalf("reference = %q, want the pinned form", got.Reference)
	}
	if got.Platform != testPlatformAMD64 {
		t.Fatalf("platform = %+v, want %+v", got.Platform, testPlatformAMD64)
	}
	if len(fake.calls) != 2 {
		t.Fatalf("calls = %v, want two distribution reads (double resolution)", fake.calls)
	}
}

// TestDockerResolveDigestChangedBetweenReads is the stale-pin scar: a tag
// that moves between the two reads must fail DIGEST_MISMATCH, never pin.
func TestDockerResolveDigestChangedBetweenReads(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{distQueue: []distOutcome{
		{res: manifestResult(testDigestA, testPlatformAMD64)},
		{res: manifestResult(testDigestB, testPlatformAMD64)},
	}}
	r := oci.NewDockerRuntime(fake)

	_, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformAMD64)
	if oci.KindOf(err) != oci.FailureKindDigestMismatch {
		t.Fatalf("kind = %q (%v), want DIGEST_MISMATCH", oci.KindOf(err), err)
	}
}

// TestDockerResolvePlatformMismatch: a single-manifest image for another
// platform cannot satisfy the request.
func TestDockerResolvePlatformMismatch(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{distQueue: []distOutcome{
		{res: manifestResult(testDigestA, testPlatformAMD64)},
		{res: manifestResult(testDigestA, testPlatformAMD64)},
	}}
	r := oci.NewDockerRuntime(fake)

	_, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformARM64)
	if oci.KindOf(err) != oci.FailureKindPlatformMismatch {
		t.Fatalf("kind = %q (%v), want PLATFORM_MISMATCH", oci.KindOf(err), err)
	}
}

// TestDockerResolveIndexPullsChild: an index descriptor resolves via
// pull+inspect to the requested platform's child digest.
func TestDockerResolveIndexPullsChild(t *testing.T) {
	t.Parallel()
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	fake.inspectImg = client.ImageInspectResult{}
	fake.inspectImg.RepoDigests = []string{"docker.io/library/alpine@" + testDigestB}
	fake.inspectImg.Os = testOSLinux
	fake.inspectImg.Architecture = testArchARM64
	r := oci.NewDockerRuntime(fake)

	got, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformARM64)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil", err)
	}
	if got.Digest != testDigestB {
		t.Fatalf("digest = %q, want the arm64 child %q", got.Digest, testDigestB)
	}
	if got.Platform != testPlatformARM64 {
		t.Fatalf("platform = %+v, want %+v", got.Platform, testPlatformARM64)
	}
	if fake.pullOpts == nil || len(fake.pullOpts.Platforms) != 1 || fake.pullOpts.Platforms[0].Architecture != testArchARM64 {
		t.Fatalf("pull options = %+v, want the requested platform", fake.pullOpts)
	}
}

// TestDockerResolveRegistryNotFoundText: the daemon surfaces a missing
// manifest on the distribution endpoint as a 500 carrying the registry's
// MANIFEST_UNKNOWN code, not as an errdefs not-found. The adapter must
// still classify it IMAGE_NOT_FOUND — and must not over-match generic
// failures that merely mention other words.
func TestDockerResolveRegistryNotFoundText(t *testing.T) {
	t.Parallel()
	daemon500 := errors.New("Error response from daemon: manifest unknown: manifest unknown")
	fake := &fakeDockerClient{distQueue: []distOutcome{{err: daemon500}}}
	r := oci.NewDockerRuntime(fake)
	if _, err := r.ResolveImage(testBackground, "alpine:nope", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("kind = %q (%v), want IMAGE_NOT_FOUND for a registry manifest-unknown", oci.KindOf(err), err)
	}

	fake = &fakeDockerClient{distQueue: []distOutcome{{err: errors.New("registry timeout after 30s")}}}
	r = oci.NewDockerRuntime(fake)
	if _, err := r.ResolveImage(testBackground, "alpine:nope", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindPullFailed {
		t.Fatalf("kind = %q (%v), want PULL_FAILED for a generic distribution failure", oci.KindOf(err), err)
	}
}

// TestDockerResolveDaemon500UnauthorizedIsNotFound: against a real daemon,
// a missing repository surfaced as a daemon 500 whose body carries the
// registry's "unauthorized: authentication required" — neither errdefs
// not-found nor a clean 401. Anonymous resolution must still read that as
// IMAGE_NOT_FOUND, not a pull failure.
func TestDockerResolveDaemon500UnauthorizedIsNotFound(t *testing.T) {
	t.Parallel()
	daemon500 := errors.Join(
		errors.New("Error response from daemon: errors:\n\tunauthorized: authentication required"),
		errdefs.ErrInternal)
	fake := &fakeDockerClient{distQueue: []distOutcome{{err: daemon500}}}
	r := oci.NewDockerRuntime(fake)

	if _, err := r.ResolveImage(testBackground, "alpine:nope", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("kind = %q (%v), want IMAGE_NOT_FOUND for a daemon-500 registry unauthorized", oci.KindOf(err), err)
	}
}

// TestDockerResolveUnauthorizedIsNotFound: against Docker Hub, a missing
// repository surfaces as 401 "unauthorized: authentication required" (the
// auth service refuses a token scope for a nonexistent repo), which the
// client classifies ErrUnauthenticated. Anonymous resolution must read
// that as IMAGE_NOT_FOUND, not a pull failure.
func TestDockerResolveUnauthorizedIsNotFound(t *testing.T) {
	t.Parallel()
	unauthenticated := errors.Join(
		errors.New("Error response from daemon: errors:\nunauthorized: authentication required"),
		errdefs.ErrUnauthenticated)
	fake := &fakeDockerClient{distQueue: []distOutcome{{err: unauthenticated}}}
	r := oci.NewDockerRuntime(fake)

	if _, err := r.ResolveImage(testBackground, "alpine:nope", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("kind = %q (%v), want IMAGE_NOT_FOUND for a registry unauthorized", oci.KindOf(err), err)
	}
}

// TestDockerResolveIndexPlatformNotListed: requesting a platform the index
// does not carry fails before any pull.
func TestDockerResolveIndexPlatformNotListed(t *testing.T) {
	t.Parallel()
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	r := oci.NewDockerRuntime(fake)

	_, err := r.ResolveImage(testBackground, "alpine:latest", oci.Platform{OS: testOSLinux, Arch: "riscv64"})
	if oci.KindOf(err) != oci.FailureKindPlatformMismatch {
		t.Fatalf("kind = %q (%v), want PLATFORM_MISMATCH", oci.KindOf(err), err)
	}
	for _, call := range fake.calls {
		if call == "pull" {
			t.Fatalf("calls = %v, want no pull for an unlisted platform", fake.calls)
		}
	}
}

// TestDockerResolveNotFoundAndUnavailable maps daemon errors onto the frozen
// kinds.
func TestDockerResolveNotFoundAndUnavailable(t *testing.T) {
	t.Parallel()
	notFound := &fakeDockerClient{distQueue: []distOutcome{
		{err: errors.Join(errors.New("manifest unknown"), errdefs.ErrNotFound)},
	}}
	r := oci.NewDockerRuntime(notFound)
	if _, err := r.ResolveImage(testBackground, "alpine:nope", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindImageNotFound {
		t.Fatalf("not-found kind = %q (%v), want IMAGE_NOT_FOUND", oci.KindOf(err), err)
	}

	down := &fakeDockerClient{distQueue: []distOutcome{
		{err: errors.Join(errors.New("connection refused"), errdefs.ErrUnavailable)},
	}}
	r = oci.NewDockerRuntime(down)
	if _, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindDaemonUnavailable {
		t.Fatalf("unavailable kind = %q (%v), want DAEMON_UNAVAILABLE", oci.KindOf(err), err)
	}
}

// TestDockerCreateValidatesBeforeDaemon: an invalid spec never reaches the
// daemon — the fake records zero calls.
func TestDockerCreateValidatesBeforeDaemon(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{}
	r := oci.NewDockerRuntime(fake)

	if _, err := r.Create(testBackground, oci.ContainerSpec{}); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("kind = %q (%v), want INVALID_SPEC", oci.KindOf(err), err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("calls = %v, want none (validation precedes daemon contact)", fake.calls)
	}
}

// TestDockerLifecycleOptions pins what the adapter sends: spec fields map to
// Config/HostConfig, stop timeout is seconds, remove is forced, and inspect
// state (incl. OOM) maps onto the neutral State.
func TestDockerLifecycleOptions(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{createID: "abc123"}
	fake.inspectOut = client.ContainerInspectResult{Container: container.InspectResponse{
		State: &container.State{Status: "exited", OOMKilled: true, ExitCode: 137},
	}}
	r := oci.NewDockerRuntime(fake)

	c, err := r.Create(testBackground, oci.ContainerSpec{
		Image:            "docker.io/library/alpine@" + testDigestA,
		Name:             testCellName,
		MemoryLimitBytes: 1 << 30,
		CPULimit:         1.5,
		PidsLimit:        64,
	})
	if err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if c.ID != "abc123" || c.Name != testCellName {
		t.Fatalf("container = %+v, want abc123/cell-0", c)
	}
	opts := fake.createOpts
	if opts.Config == nil || opts.Config.Image != "docker.io/library/alpine@"+testDigestA {
		t.Fatalf("create config = %+v, want the pinned image", opts.Config)
	}
	if opts.HostConfig == nil || opts.HostConfig.Memory != 1<<30 || opts.HostConfig.NanoCPUs != 1500000000 {
		t.Fatalf("host config = %+v, want memory 1GiB and 1.5 CPUs in nanoCPUs", opts.HostConfig)
	}
	if opts.HostConfig.PidsLimit == nil || *opts.HostConfig.PidsLimit != 64 {
		t.Fatalf("pids limit = %v, want 64", opts.HostConfig.PidsLimit)
	}

	if err := r.Start(testBackground, c.ID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	state, err := r.Inspect(testBackground, c.ID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if !state.OOMKilled || state.ExitCode != 137 || !state.Exited || state.Ready() {
		t.Fatalf("state = %+v, want OOM-killed exit 137, exited, not ready", state)
	}
	if err := r.Stop(testBackground, c.ID, 10*time.Second); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	if fake.stopOpts.Timeout == nil || *fake.stopOpts.Timeout != 10 {
		t.Fatalf("stop timeout = %v, want 10 seconds", fake.stopOpts.Timeout)
	}
	if err := r.Remove(testBackground, c.ID); err != nil {
		t.Fatalf("Remove = %v, want nil", err)
	}
	if !fake.removeOpts.Force {
		t.Fatal("remove options Force = false, want forced deletion")
	}
}

// TestDockerCreateMapsCommand: the spec's command reaches the daemon
// verbatim in Config.Cmd.
func TestDockerCreateMapsCommand(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{createID: "cmd-1"}
	r := oci.NewDockerRuntime(fake)

	spec := oci.ContainerSpec{
		Image:   "docker.io/library/alpine@" + testDigestA,
		Command: []string{testSleepCmd, "30"},
	}
	if _, err := r.Create(testBackground, spec); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if !slices.Equal(fake.createOpts.Config.Cmd, spec.Command) {
		t.Fatalf("config cmd = %v, want %v", fake.createOpts.Config.Cmd, spec.Command)
	}
}

// TestDockerCreateMapsHardening: UID, read-only rootfs, cap-drop,
// no-new-privileges, binds, and network mode reach the daemon verbatim.
func TestDockerCreateMapsHardening(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{createID: "hard-1"}
	r := oci.NewDockerRuntime(fake)

	spec := oci.ContainerSpec{
		Image:             "docker.io/library/alpine@" + testDigestA,
		UID:               "1000:1000",
		ReadonlyRootfs:    true,
		CapDrop:           []string{"ALL"},
		NoNewPrivileges:   true,
		Network:           oci.NetworkBridge,
		NetworkAttachment: testBridgeName,
		Binds:             []string{"vol:/data:rw"},
	}
	if _, err := r.Create(testBackground, spec); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	opts := fake.createOpts
	if opts.Config == nil || opts.Config.User != "1000:1000" {
		t.Fatalf("config user = %+v, want 1000:1000", opts.Config)
	}
	hc := opts.HostConfig
	if hc == nil || !hc.ReadonlyRootfs {
		t.Fatalf("readonly rootfs = %+v, want true", hc)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) {
		t.Fatalf("capdrop = %v, want [ALL]", hc.CapDrop)
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("security opt = %v, want no-new-privileges:true", hc.SecurityOpt)
	}
	if string(hc.NetworkMode) != testBridgeName {
		t.Fatalf("network mode = %q, want the bridge name", hc.NetworkMode)
	}
	if !slices.Equal(hc.Binds, spec.Binds) {
		t.Fatalf("binds = %v, want %v", hc.Binds, spec.Binds)
	}

	// Network none is explicit, never the daemon default.
	fake2 := &fakeDockerClient{createID: "hard-2"}
	r2 := oci.NewDockerRuntime(fake2)
	if _, err := r2.Create(testBackground, oci.ContainerSpec{
		Image:   "docker.io/library/alpine@" + testDigestA,
		Network: oci.NetworkNone,
	}); err != nil {
		t.Fatalf("Create(none) = %v, want nil", err)
	}
	if string(fake2.createOpts.HostConfig.NetworkMode) != "none" {
		t.Fatalf("network mode = %q, want none", fake2.createOpts.HostConfig.NetworkMode)
	}
}

// TestDockerCreateRejectsMalformedHardening: named users, unknown network
// modes, a bridge without a name, and empty capabilities are refused
// INVALID_SPEC before any daemon contact.
func TestDockerCreateRejectsMalformedHardening(t *testing.T) {
	t.Parallel()
	for name, spec := range map[string]oci.ContainerSpec{
		"named user":          {Image: testImageRef, UID: "root", Network: oci.NetworkNone},
		"unknown network":     {Image: testImageRef, Network: "host"},
		"bridge without name": {Image: testImageRef, Network: oci.NetworkBridge},
		"none with name":      {Image: testImageRef, Network: oci.NetworkNone, NetworkAttachment: "x"},
		"empty capability":    {Image: testImageRef, CapDrop: []string{""}, Network: oci.NetworkNone},
		"empty bind":          {Image: testImageRef, Binds: []string{""}, Network: oci.NetworkNone},
	} {
		fake := &fakeDockerClient{}
		r := oci.NewDockerRuntime(fake)
		if _, err := r.Create(testBackground, spec); oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Fatalf("%s: kind = %q (%v), want INVALID_SPEC", name, oci.KindOf(err), err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("%s: calls = %v, want none (validation precedes daemon contact)", name, fake.calls)
		}
	}
}

// TestDockerVolumeOps: volume inspect/remove map through the adapter with
// forced removal, and absence stays INSPECT_FAILED wrapping not-found.
func TestDockerVolumeOps(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{}
	fake.volumeOut.Volume.Name = testVolumeID
	r := oci.NewDockerRuntime(fake)

	v, err := r.InspectVolume(testBackground, testVolumeID)
	if err != nil {
		t.Fatalf("InspectVolume = %v, want nil", err)
	}
	if v.ID != testVolumeID || v.Name != testVolumeID {
		t.Fatalf("volume = %+v, want vol-1", v)
	}
	if err := r.RemoveVolume(testBackground, testVolumeID); err != nil {
		t.Fatalf("RemoveVolume = %v, want nil", err)
	}
	if !fake.volumeRemoveOpts.Force {
		t.Fatal("volume remove Force = false, want forced deletion")
	}

	fake.volumeInspectErr = errors.Join(errors.New("no such volume"), errdefs.ErrNotFound)
	if _, err := r.InspectVolume(testBackground, testVolumeID); oci.KindOf(err) != oci.FailureKindInspectFailed || !oci.IsNotFound(err) {
		t.Fatalf("absent inspect kind = %q IsNotFound=%v (%v), want INSPECT_FAILED + not-found", oci.KindOf(err), oci.IsNotFound(err), err)
	}
	fake.volumeRemoveErr = errors.New("volume is in use")
	if err := r.RemoveVolume(testBackground, testVolumeID); oci.KindOf(err) != oci.FailureKindRemoveFailed {
		t.Fatalf("remove kind = %q (%v), want REMOVE_FAILED", oci.KindOf(err), err)
	}
}

// TestDockerNetworkOps: create/inspect/remove map through the adapter; the
// Internal flag reaches the daemon verbatim and inspect reports it back.
func TestDockerNetworkOps(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{networkCreateID: testNetworkID}
	fake.networkOut.Network.ID = testNetworkID
	fake.networkOut.Network.Name = testBridgeName
	fake.networkOut.Network.Internal = true
	r := oci.NewDockerRuntime(fake)

	n, err := r.CreateNetwork(testBackground, testBridgeName, oci.NetworkOptions{Internal: true})
	if err != nil {
		t.Fatalf("CreateNetwork = %v, want nil", err)
	}
	if n.ID != testNetworkID || n.Name != testBridgeName || !n.Internal {
		t.Fatalf("network = %+v, want net-1/skewdeploy-run-bridge/internal", n)
	}
	if !fake.networkCreateOpt.Internal {
		t.Fatal("create options Internal = false, want true (the bridge must have no egress)")
	}
	if fake.networkCreateOpt.Driver != "bridge" {
		t.Fatalf("driver = %q, want bridge", fake.networkCreateOpt.Driver)
	}

	got, err := r.InspectNetwork(testBackground, testNetworkID)
	if err != nil {
		t.Fatalf("InspectNetwork = %v, want nil", err)
	}
	if !got.Internal || got.Name != testBridgeName {
		t.Fatalf("inspected = %+v, want the internal bridge", got)
	}

	if err := r.RemoveNetwork(testBackground, testNetworkID); err != nil {
		t.Fatalf("RemoveNetwork = %v, want nil", err)
	}

	fake.networkInspectEr = errors.Join(errors.New("network not found"), errdefs.ErrNotFound)
	if _, err := r.InspectNetwork(testBackground, testNetworkID); !oci.IsNotFound(err) {
		t.Fatalf("absent inspect IsNotFound = false (%v), want true", err)
	}
}

// TestDockerResolveRejectsInvalidRequestedPlatform: a malformed requested
// platform is INVALID_SPEC before any daemon contact.
func TestDockerResolveRejectsInvalidRequestedPlatform(t *testing.T) {
	t.Parallel()
	for name, platform := range map[string]oci.Platform{
		"os without arch":     {OS: testOSLinux},
		"arch without os":     {Arch: testArchAMD64},
		"variant without os":  {Variant: "v7"},
		"uppercase os":        {OS: "Linux", Arch: testArchAMD64},
		"whitespace in arch":  {OS: testOSLinux, Arch: "amd 64"},
		"overlong token":      {OS: strings.Repeat("l", 33), Arch: testArchAMD64},
		"bad separator":       {OS: testOSLinux, Arch: "amd//64"},
		"pathy arch":          {OS: testOSLinux, Arch: "amd/64"},
		"leading separator":   {OS: "-linux", Arch: testArchAMD64},
		"overlong variant":    {OS: testOSLinux, Arch: testArchARM64, Variant: strings.Repeat("v", 33)},
		"variant with spaces": {OS: testOSLinux, Arch: testArchARM64, Variant: "v8 beta"},
	} {
		fake := &fakeDockerClient{}
		r := oci.NewDockerRuntime(fake)
		_, err := r.ResolveImage(testBackground, "alpine:latest", platform)
		if oci.KindOf(err) != oci.FailureKindInvalidSpec {
			t.Errorf("%s: kind = %q (%v), want INVALID_SPEC", name, oci.KindOf(err), err)
		}
		if len(fake.calls) != 0 {
			t.Errorf("%s: calls = %v, want none (validation precedes daemon contact)", name, fake.calls)
		}
	}
}

// TestDockerResolveRejectsNonSHA256DescriptorDigest: a descriptor digest that
// is not sha256 is never pinned into a reference.
func TestDockerResolveRejectsNonSHA256DescriptorDigest(t *testing.T) {
	t.Parallel()
	sha512 := "sha512:" + strings.Repeat("ab", 64)
	fake := &fakeDockerClient{distQueue: []distOutcome{
		{res: manifestResult(sha512, testPlatformAMD64)},
		{res: manifestResult(sha512, testPlatformAMD64)},
	}}
	r := oci.NewDockerRuntime(fake)
	if _, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("kind = %q (%v), want INVALID_SPEC for a non-sha256 descriptor digest", oci.KindOf(err), err)
	}
}

// TestDockerResolveSingleManifestWithoutPlatformFacts: when neither the
// descriptor nor the request carries a platform, the resolution cannot be
// verified and must be refused rather than returned unchecked.
func TestDockerResolveSingleManifestWithoutPlatformFacts(t *testing.T) {
	t.Parallel()
	res := manifestResult(testDigestA, testPlatformAMD64)
	res.Descriptor.Platform = nil
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: res}, {res: res}}}
	r := oci.NewDockerRuntime(fake)
	if _, err := r.ResolveImage(testBackground, "alpine:latest", oci.Platform{}); oci.KindOf(err) != oci.FailureKindInvalidSpec {
		t.Fatalf("kind = %q (%v), want INVALID_SPEC when no platform can be verified", oci.KindOf(err), err)
	}
}

// indexPullFake scripts an index double-resolution plus a pull+inspect of
// the requested platform for one ResolveImage call.
func indexPullFake(repoDigests []string) *fakeDockerClient {
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	fake.inspectImg = client.ImageInspectResult{}
	fake.inspectImg.Os = testOSLinux
	fake.inspectImg.Architecture = testArchARM64
	fake.inspectImg.RepoDigests = repoDigests
	return fake
}

// TestDockerResolveIndexSelectsMatchingRepoDigest: the pinned digest comes
// from the repo-digest entry for the resolved repository, never the first
// entry in RepoDigests, and a malformed entry in that list poisons the
// selection rather than being silently skipped.
func TestDockerResolveIndexSelectsMatchingRepoDigest(t *testing.T) {
	t.Parallel()

	poisoned := indexPullFake([]string{
		"docker.io/library/other@" + testDigestA,
		"docker.io/library/alpine@sha256:" + strings.Repeat("A", 64), // parses, fails sha256 pin
		"docker.io/library/alpine@" + testDigestB,
	})
	if _, err := oci.NewDockerRuntime(poisoned).ResolveImage(testBackground, "alpine:latest", testPlatformARM64); oci.KindOf(err) != oci.FailureKindPullFailed {
		t.Fatalf("kind = %q (%v), want PULL_FAILED for a malformed repo digest entry", oci.KindOf(err), err)
	}

	ok := indexPullFake([]string{
		"docker.io/library/other@" + testDigestA,
		"docker.io/library/alpine@" + testDigestB,
	})
	got, err := oci.NewDockerRuntime(ok).ResolveImage(testBackground, "alpine:latest", testPlatformARM64)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil", err)
	}
	if got.Digest != testDigestB || got.Reference != "docker.io/library/alpine@"+testDigestB {
		t.Fatalf("resolution = %+v, want the alpine repo digest %q", got, testDigestB)
	}
}

// TestDockerResolveIndexWithoutMatchingRepoDigest: a pull whose repo digests
// carry no entry for the resolved repository cannot be pinned.
func TestDockerResolveIndexWithoutMatchingRepoDigest(t *testing.T) {
	t.Parallel()
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	fake.inspectImg = client.ImageInspectResult{}
	fake.inspectImg.Os = testOSLinux
	fake.inspectImg.Architecture = testArchARM64
	fake.inspectImg.RepoDigests = []string{"docker.io/library/other@" + testDigestA}
	r := oci.NewDockerRuntime(fake)
	if _, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformARM64); oci.KindOf(err) != oci.FailureKindPullFailed {
		t.Fatalf("kind = %q (%v), want PULL_FAILED when no repo digest matches", oci.KindOf(err), err)
	}
}

// TestDockerResolveIndexRejectedInspectedPlatform covers the three ways the
// daemon's reported platform fails verification: malformed tokens, a
// mismatch against the request, and absence with no request to fall back on.
func TestDockerResolveIndexRejectedInspectedPlatform(t *testing.T) {
	t.Parallel()
	newFake := func(os_, arch string) *fakeDockerClient {
		idx := indexResult()
		fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
		fake.inspectImg = client.ImageInspectResult{}
		fake.inspectImg.Os = os_
		fake.inspectImg.Architecture = arch
		fake.inspectImg.RepoDigests = []string{"docker.io/library/alpine@" + testDigestB}
		return fake
	}
	for name, tc := range map[string]struct {
		platform oci.Platform
		request  oci.Platform
		want     oci.FailureKind
	}{
		"malformed inspected os":     {oci.Platform{OS: "linux\n", Arch: testArchAMD64}, testPlatformARM64, oci.FailureKindPullFailed},
		"mismatch with request":      {oci.Platform{OS: testOSLinux, Arch: testArchAMD64}, testPlatformARM64, oci.FailureKindPlatformMismatch},
		"inspected without platform": {oci.Platform{}, oci.Platform{}, oci.FailureKindPullFailed},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFake(tc.platform.OS, tc.platform.Arch)
			r := oci.NewDockerRuntime(fake)
			_, err := r.ResolveImage(testBackground, "alpine:latest", tc.request)
			if oci.KindOf(err) != tc.want {
				t.Fatalf("kind = %q (%v), want %s", oci.KindOf(err), err, tc.want)
			}
		})
	}
}

// TestDockerResolveIndexTrustsRequestWhenDaemonReportsNothing: a pull with a
// requested platform whose inspect reports nothing falls back to the request
// (the daemon verified nothing, but the request is explicit and valid).
func TestDockerResolveIndexTrustsRequestWhenDaemonReportsNothing(t *testing.T) {
	t.Parallel()
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	fake.inspectImg = client.ImageInspectResult{}
	fake.inspectImg.RepoDigests = []string{"docker.io/library/alpine@" + testDigestB}
	r := oci.NewDockerRuntime(fake)
	got, err := r.ResolveImage(testBackground, "alpine:latest", testPlatformARM64)
	if err != nil {
		t.Fatalf("ResolveImage = %v, want nil", err)
	}
	if got.Platform != testPlatformARM64 {
		t.Fatalf("platform = %+v, want the requested platform back", got.Platform)
	}
}

// TestDockerPullPinsResolvedReference: Pull re-pulls the canonical pinned
// reference produced by resolution, not the caller's mutable tag.
func TestDockerPullPinsResolvedReference(t *testing.T) {
	t.Parallel()
	idx := indexResult()
	fake := &fakeDockerClient{distQueue: []distOutcome{{res: idx}, {res: idx}}}
	fake.inspectImg = client.ImageInspectResult{}
	fake.inspectImg.Os = testOSLinux
	fake.inspectImg.Architecture = testArchARM64
	fake.inspectImg.RepoDigests = []string{"docker.io/library/alpine@" + testDigestB}
	r := oci.NewDockerRuntime(fake)
	if _, err := r.Pull(testBackground, "alpine:latest", testPlatformARM64); err != nil {
		t.Fatalf("Pull = %v, want nil", err)
	}
	if fake.pullRef != "docker.io/library/alpine@"+testDigestB {
		t.Fatalf("pull ref = %q, want the pinned reference", fake.pullRef)
	}
}

// TestDockerPullWaitErrorSurfaces: a pull whose stream ends in an error is
// PULL_FAILED, and the pull path of Pull() resolves first.
func TestDockerPullWaitErrorSurfaces(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{
		distQueue: []distOutcome{
			{res: manifestResult(testDigestA, testPlatformAMD64)},
			{res: manifestResult(testDigestA, testPlatformAMD64)},
		},
		pullWait: errors.New("registry EOF"),
	}
	r := oci.NewDockerRuntime(fake)

	if _, err := r.Pull(testBackground, "alpine:latest", testPlatformAMD64); oci.KindOf(err) != oci.FailureKindPullFailed {
		t.Fatalf("kind = %q (%v), want PULL_FAILED", oci.KindOf(err), err)
	}
}

// TestDockerCancelledContext: a born-cancelled context is CANCELLED before
// any daemon call.
func TestDockerCancelledContext(t *testing.T) {
	t.Parallel()
	fake := &fakeDockerClient{}
	r := oci.NewDockerRuntime(fake)
	ctx, cancel := context.WithCancel(testBackground)
	cancel()

	_, err := r.Create(ctx, oci.ContainerSpec{Image: "docker.io/library/alpine@" + testDigestA})
	if oci.KindOf(err) != oci.FailureKindCancelled {
		t.Fatalf("kind = %q (%v), want CANCELLED", oci.KindOf(err), err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("calls = %v, want none with a cancelled context", fake.calls)
	}
}

// TestDockerErrorsNeverRenderDaemonText: a daemon error carrying a socket
// path and a credential-shaped value must not reach the rendered message.
func TestDockerErrorsNeverRenderDaemonText(t *testing.T) {
	t.Parallel()
	leaky := errors.New("dial unix /var/run/docker.sock: connect: token=hunter2 denied")
	fake := &fakeDockerClient{startErr: leaky}
	r := oci.NewDockerRuntime(fake)

	err := r.Start(testBackground, "abc123")
	rendered := err.Error()
	for _, leaked := range []string{"hunter2", "docker.sock", "/var/run"} {
		if strings.Contains(rendered, leaked) {
			t.Fatalf("rendered error %q leaked daemon text %q", rendered, leaked)
		}
	}
	if oci.KindOf(err) != oci.FailureKindStartFailed {
		t.Fatalf("kind = %q, want START_FAILED", oci.KindOf(err))
	}
}
