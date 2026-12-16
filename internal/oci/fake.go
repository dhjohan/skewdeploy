package oci

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
)

// FakeRuntime is the in-memory Runtime test double: it records every call in
// order, returns scripted errors verbatim when set, and otherwise behaves
// like a tiny faithful runtime (create → start → inspect → stop → remove).
// Production code never depends on it; it exists so every consumer boundary
// has a deterministic fake, per the repo's boundary rule.
type FakeRuntime struct {
	mu sync.Mutex

	// Calls records each operation as "op:arg" in call order, e.g.
	// "resolve:alpine:latest", "create:<image>", "inspect:<id>".
	Calls []string

	// Resolved is returned by ResolveImage and Pull when no scripted error
	// is set. An empty Digest makes resolution report IMAGE_NOT_FOUND.
	Resolved ResolvedImage

	// NetworkAddress is reported by Inspect for a running container whose
	// state does not carry an explicit address. Tests script it to model
	// the single per-run attachment.
	NetworkAddress string

	// Scripted errors, returned verbatim (and left classified or not, as the
	// test set them) when non-nil. Nil means "behave normally".
	ResolveErr error
	PullErr    error
	CreateErr  error
	StartErr   error
	InspectErr error
	StopErr    error
	RemoveErr  error

	// InspectVolumeErr and RemoveVolumeErr script volume-operation failures.
	InspectVolumeErr error
	RemoveVolumeErr  error

	// CreateNetworkErr, InspectNetworkErr, and RemoveNetworkErr script
	// network-operation failures.
	CreateNetworkErr  error
	InspectNetworkErr error
	RemoveNetworkErr  error

	containers map[string]*fakeContainer
	volumes    map[string]Volume
	networks   map[string]Network
	nextID     int
}

type fakeContainer struct {
	spec  ContainerSpec
	state State
}

// containerLocked resolves a container reference the way the daemon does: by
// id or by the name supplied at create time. It returns the canonical map key
// so Remove deletes the entry rather than leaving a stale name alias.
func (f *FakeRuntime) containerLocked(ref string) (string, *fakeContainer, bool) {
	if c, ok := f.containers[ref]; ok {
		return ref, c, true
	}
	for id, c := range f.containers {
		if c.spec.Name != "" && c.spec.Name == ref {
			return id, c, true
		}
	}
	return "", nil, false
}

// NewFakeRuntime returns a fake whose default resolution is a valid
// linux/amd64 digest-pinned image, so tests that do not care about
// resolution get a well-formed one.
func NewFakeRuntime() *FakeRuntime {
	digest := sha256Algo + strings.Repeat("a", sha256Hex)
	return &FakeRuntime{
		Resolved: ResolvedImage{
			Reference: "example.invalid/test@" + digest,
			Digest:    digest,
			Platform:  Platform{OS: "linux", Arch: "amd64"},
		},
		containers: map[string]*fakeContainer{},
		volumes:    map[string]Volume{},
		networks:   map[string]Network{},
	}
}

// SeedNetwork registers a network as existing (test scaffolding).
func (f *FakeRuntime) SeedNetwork(id string, internal bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[id] = Network{ID: id, Name: id, Internal: internal}
}

// SeedVolume registers a volume as existing (test scaffolding: volumes are
// created by their owners, never by this fake's contract).
func (f *FakeRuntime) SeedVolume(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[id] = Volume{ID: id, Name: id}
}

// SetState replaces a container's scripted state (test scaffolding: drive a
// container to exited/OOM without standing up a daemon). It accepts an id or
// a create-time name; unknown references are ignored.
func (f *FakeRuntime) SetState(ref string, state State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, c, ok := f.containerLocked(ref); ok {
		c.state = state
	}
}

// CreatedSpec returns the spec a container was created from (test scaffolding:
// assert the exact environment, tmpfs, labels, and hardening a consumer passed
// without a daemon). An unknown reference reports false.
func (f *FakeRuntime) CreatedSpec(ref string) (ContainerSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, c, ok := f.containerLocked(ref); ok {
		return c.spec, true
	}
	return ContainerSpec{}, false
}

func (f *FakeRuntime) record(call string) {
	f.Calls = append(f.Calls, call)
}

// Compile-time proof the fake satisfies the boundary it stands in for.
var _ Runtime = (*FakeRuntime)(nil)

// ResolveImage implements Runtime.
func (f *FakeRuntime) ResolveImage(ctx context.Context, ref string, platform Platform) (ResolvedImage, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("resolve:" + ref)
	if err := ctx.Err(); err != nil {
		return ResolvedImage{}, classifyContext(opResolve, err)
	}
	if f.ResolveErr != nil {
		return ResolvedImage{}, f.ResolveErr
	}
	return f.resolvedLocked(opResolve, platform)
}

// Pull implements Runtime.
func (f *FakeRuntime) Pull(ctx context.Context, ref string, platform Platform) (ResolvedImage, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("pull:" + ref)
	if err := ctx.Err(); err != nil {
		return ResolvedImage{}, classifyContext(opPull, err)
	}
	if f.PullErr != nil {
		return ResolvedImage{}, f.PullErr
	}
	return f.resolvedLocked(opPull, platform)
}

func (f *FakeRuntime) resolvedLocked(op string, platform Platform) (ResolvedImage, error) {
	if f.Resolved.Digest == "" {
		return ResolvedImage{}, newError(FailureKindImageNotFound, op, "image not found", nil)
	}
	if platform.OS != "" && platform.Arch != "" &&
		(platform.OS != f.Resolved.Platform.OS || platform.Arch != f.Resolved.Platform.Arch ||
			(platform.Variant != "" && platform.Variant != f.Resolved.Platform.Variant)) {
		return ResolvedImage{}, newError(FailureKindPlatformMismatch, op, "no image for the requested platform", nil)
	}
	return f.Resolved, nil
}

// Create implements Runtime.
func (f *FakeRuntime) Create(ctx context.Context, spec ContainerSpec) (Container, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create:" + spec.Image)
	if err := ctx.Err(); err != nil {
		return Container{}, classifyContext(opCreate, err)
	}
	if err := spec.Validate(); err != nil {
		return Container{}, err
	}
	if f.CreateErr != nil {
		return Container{}, f.CreateErr
	}
	f.nextID++
	id := fmt.Sprintf("fake-container-%d", f.nextID)
	f.containers[id] = &fakeContainer{spec: spec}
	name := spec.Name
	if name == "" {
		name = id
	}
	return Container{ID: id, Name: name, Image: spec.Image}, nil
}

// Start implements Runtime.
func (f *FakeRuntime) Start(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start:" + id)
	if err := ctx.Err(); err != nil {
		return classifyContext(opStart, err)
	}
	if f.StartErr != nil {
		return f.StartErr
	}
	_, c, ok := f.containerLocked(id)
	if !ok {
		return newError(FailureKindStartFailed, opStart, "no such container", errdefs.ErrNotFound)
	}
	c.state = State{Running: true}
	return nil
}

// Inspect implements Runtime.
func (f *FakeRuntime) Inspect(ctx context.Context, id string) (State, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect:" + id)
	if err := ctx.Err(); err != nil {
		return State{}, classifyContext(opInspect, err)
	}
	if f.InspectErr != nil {
		return State{}, f.InspectErr
	}
	_, c, ok := f.containerLocked(id)
	if !ok {
		return State{}, newError(FailureKindInspectFailed, opInspect, "no such container", errdefs.ErrNotFound)
	}
	state := c.state
	if state.Running && state.NetworkAddress == "" {
		state.NetworkAddress = f.NetworkAddress
	}
	return state, nil
}

// Stop implements Runtime.
func (f *FakeRuntime) Stop(ctx context.Context, id string, _ time.Duration) error {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("stop:" + id)
	if err := ctx.Err(); err != nil {
		return classifyContext(opStop, err)
	}
	if f.StopErr != nil {
		return f.StopErr
	}
	_, c, ok := f.containerLocked(id)
	if !ok {
		return newError(FailureKindStopFailed, opStop, "no such container", errdefs.ErrNotFound)
	}
	c.state = State{Exited: true}
	return nil
}

// Remove implements Runtime.
func (f *FakeRuntime) Remove(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove:" + id)
	if err := ctx.Err(); err != nil {
		return classifyContext(opRemove, err)
	}
	if f.RemoveErr != nil {
		return f.RemoveErr
	}
	key, _, ok := f.containerLocked(id)
	if !ok {
		return newError(FailureKindRemoveFailed, opRemove, "no such container", errdefs.ErrNotFound)
	}
	delete(f.containers, key)
	return nil
}

// InspectVolume implements Runtime.
func (f *FakeRuntime) InspectVolume(ctx context.Context, id string) (Volume, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect-volume:" + id)
	if err := ctx.Err(); err != nil {
		return Volume{}, classifyContext(opInspect, err)
	}
	if f.InspectVolumeErr != nil {
		return Volume{}, f.InspectVolumeErr
	}
	v, ok := f.volumes[id]
	if !ok {
		return Volume{}, newError(FailureKindInspectFailed, opInspect, "no such volume", errdefs.ErrNotFound)
	}
	return v, nil
}

// CreateNetwork implements Runtime.
func (f *FakeRuntime) CreateNetwork(ctx context.Context, name string, opts NetworkOptions) (Network, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create-network:" + name)
	if err := ctx.Err(); err != nil {
		return Network{}, classifyContext(opNetworkCreate, err)
	}
	if strings.TrimSpace(name) == "" {
		return Network{}, newError(FailureKindInvalidSpec, opNetworkCreate, "network name is required", nil)
	}
	if err := opts.Validate(); err != nil {
		return Network{}, err
	}
	if f.CreateNetworkErr != nil {
		return Network{}, f.CreateNetworkErr
	}
	f.nextID++
	id := fmt.Sprintf("fake-network-%d", f.nextID)
	n := Network{ID: id, Name: name, Internal: opts.Internal}
	f.networks[id] = n
	return n, nil
}

// InspectNetwork implements Runtime.
func (f *FakeRuntime) InspectNetwork(ctx context.Context, id string) (Network, error) {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("inspect-network:" + id)
	if err := ctx.Err(); err != nil {
		return Network{}, classifyContext(opInspect, err)
	}
	if f.InspectNetworkErr != nil {
		return Network{}, f.InspectNetworkErr
	}
	n, ok := f.networks[id]
	if !ok {
		return Network{}, newError(FailureKindInspectFailed, opInspect, "no such network", errdefs.ErrNotFound)
	}
	return n, nil
}

// RemoveNetwork implements Runtime.
func (f *FakeRuntime) RemoveNetwork(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove-network:" + id)
	if err := ctx.Err(); err != nil {
		return classifyContext(opNetworkRemove, err)
	}
	if f.RemoveNetworkErr != nil {
		return f.RemoveNetworkErr
	}
	if _, ok := f.networks[id]; !ok {
		return newError(FailureKindRemoveFailed, opNetworkRemove, "no such network", errdefs.ErrNotFound)
	}
	delete(f.networks, id)
	return nil
}

// RemoveVolume implements Runtime.
func (f *FakeRuntime) RemoveVolume(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove-volume:" + id)
	if err := ctx.Err(); err != nil {
		return classifyContext(opRemove, err)
	}
	if f.RemoveVolumeErr != nil {
		return f.RemoveVolumeErr
	}
	if _, ok := f.volumes[id]; !ok {
		return newError(FailureKindRemoveFailed, opRemove, "no such volume", errdefs.ErrNotFound)
	}
	delete(f.volumes, id)
	return nil
}
