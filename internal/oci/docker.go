package oci

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// dockerAPI is the SDK surface the adapter uses. *client.Client satisfies
// it; tests script it. The daemon is the only transport — no process ever
// executes to satisfy a Runtime call.
type dockerAPI interface {
	Ping(ctx context.Context, options client.PingOptions) (client.PingResult, error)
	DistributionInspect(ctx context.Context, imageRef string, options client.DistributionInspectOptions) (client.DistributionInspectResult, error)
	ImagePull(ctx context.Context, refStr string, options client.ImagePullOptions) (client.ImagePullResponse, error)
	ImageInspect(ctx context.Context, imageID string, inspectOpts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error)
	ContainerStart(ctx context.Context, containerID string, options client.ContainerStartOptions) (client.ContainerStartResult, error)
	ContainerInspect(ctx context.Context, containerID string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ContainerStop(ctx context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	VolumeInspect(ctx context.Context, volumeID string, options client.VolumeInspectOptions) (client.VolumeInspectResult, error)
	VolumeRemove(ctx context.Context, volumeID string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error)
	NetworkCreate(ctx context.Context, name string, options client.NetworkCreateOptions) (client.NetworkCreateResult, error)
	NetworkInspect(ctx context.Context, networkID string, options client.NetworkInspectOptions) (client.NetworkInspectResult, error)
	NetworkRemove(ctx context.Context, networkID string, options client.NetworkRemoveOptions) (client.NetworkRemoveResult, error)
}

var _ dockerAPI = (*client.Client)(nil)

// DockerRuntime is the daemon-backed Runtime. It only speaks to the daemon
// through dockerAPI and classifies every failure into the frozen taxonomy.
type DockerRuntime struct {
	api dockerAPI
}

var _ Runtime = (*DockerRuntime)(nil)

// NewDockerRuntime wraps an SDK-shaped client for tests and embedding.
func NewDockerRuntime(api dockerAPI) *DockerRuntime {
	return &DockerRuntime{api: api}
}

// NewDockerRuntimeFromEnv builds a client from the standard environment
// (DOCKER_HOST etc.), negotiates the API version, and pings the daemon once:
// an unreachable daemon fails construction with DAEMON_UNAVAILABLE instead
// of surfacing later as an ambiguous first-operation error.
func NewDockerRuntimeFromEnv(ctx context.Context) (*DockerRuntime, error) {
	ctx = contextOrBackground(ctx)
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, newError(FailureKindDaemonUnavailable, opBase, "failed to construct docker client", err)
	}
	r := &DockerRuntime{api: cli}
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		// Construction failed, so the caller never receives (and never closes)
		// this client; release its connection pool here instead of leaking it.
		_ = cli.Close()
		return nil, mapDaemonError(opBase, FailureKindDaemonUnavailable, FailureKindDaemonUnavailable, err)
	}
	return r, nil
}

// isRegistryNotFound reports whether a distribution-inspect failure means
// the reference does not exist in the registry. Errdefs alone is
// insufficient here (all three observed against a real daemon): a missing
// manifest can surface as a daemon 500 carrying the registry's
// MANIFEST_UNKNOWN code; Docker Hub's auth service refuses a token scope
// for a nonexistent repository with "unauthorized: authentication
// required", which the daemon propagates under a 500 — so the caller
// checks ErrUnauthenticated (daemons that do return a clean 401) alongside
// this text match. Scoped to distribution reads only — container/volume
// absence goes through errdefs.IsNotFound via the not-found cause. The
// unauthenticated arm also catches private images resolved without
// credentials; for anonymous public resolution both read as "not
// resolvable", which is the actionable classification.
func isRegistryNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "manifest_unknown") ||
		strings.Contains(msg, "manifest unknown") ||
		strings.Contains(msg, "name_unknown") ||
		strings.Contains(msg, "name unknown") ||
		strings.Contains(msg, "unauthorized: authentication required")
}

// mapDaemonError is the single error-mapping funnel: context failures keep
// their frozen kinds, unreachable daemon is DAEMON_UNAVAILABLE, not-found
// takes the caller's kind, and everything else takes the operation's failed
// kind. Details are static strings; the cause is wrapped, never rendered.
func mapDaemonError(op string, failed, notFound FailureKind, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return classifyContext(op, err)
	case errdefs.IsUnavailable(err):
		return newError(FailureKindDaemonUnavailable, op, "daemon unreachable", err)
	case errdefs.IsNotFound(err):
		return newError(notFound, op, "not found", err)
	default:
		return newError(failed, op, "daemon operation failed", err)
	}
}

// ResolveImage implements Runtime with the double-resolution digest
// procedure: inspect the distribution twice and compare digests, so a tag
// that moved between reads is DIGEST_MISMATCH instead of a stale pin. When
// the descriptor is an index (the registry returned a multi-arch list), the
// child manifest for the requested platform is pulled and its digest read
// back from inspect — the only daemon-supported way to select a child.
func (r *DockerRuntime) ResolveImage(ctx context.Context, ref string, platform Platform) (ResolvedImage, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return ResolvedImage{}, classifyContext(opResolve, err)
	}
	if platformErr := platformError(platform, false); platformErr != nil {
		return ResolvedImage{}, platformErr
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ResolvedImage{}, newError(FailureKindInvalidSpec, opResolve, "invalid image reference", err)
	}
	refStr := named.String()

	first, err := r.distribution(ctx, refStr)
	if err != nil {
		return ResolvedImage{}, err
	}
	second, err := r.distribution(ctx, refStr)
	if err != nil {
		return ResolvedImage{}, err
	}
	if first.Digest != second.Digest {
		return ResolvedImage{}, newError(FailureKindDigestMismatch, opResolve, "image digest changed between resolutions", nil)
	}
	if !isSHA256Digest(first.Digest) || !isSHA256Digest(second.Digest) {
		return ResolvedImage{}, newError(FailureKindInvalidSpec, opResolve, "descriptor digest is not a lowercase sha256 digest", nil)
	}
	if first.IsIndex {
		if platform.OS != "" && !platformInList(platform, first.Platforms) {
			return ResolvedImage{}, newError(FailureKindPlatformMismatch, opResolve, "no image for the requested platform", nil)
		}
		return r.pullAndInspect(ctx, named, platform)
	}

	// Single manifest: the descriptor is the resolved manifest.
	resolvedPlatform := first.Platform
	if platform.OS != "" {
		if resolvedPlatform.OS != "" && !samePlatform(platform, resolvedPlatform) {
			return ResolvedImage{}, newError(FailureKindPlatformMismatch, opResolve, "image is for a different platform", nil)
		}
		if resolvedPlatform.OS == "" {
			resolvedPlatform = platform
		}
	}
	pinned, err := withDigest(named, first.Digest)
	if err != nil {
		return ResolvedImage{}, newError(FailureKindInvalidSpec, opResolve, "invalid resolved digest", err)
	}
	resolved := ResolvedImage{Reference: pinned, Digest: first.Digest, Platform: resolvedPlatform}
	if err := resolved.Validate(); err != nil {
		return ResolvedImage{}, err
	}
	return resolved, nil
}

// distribution is one DistributionInspect read: digest, descriptor platform,
// the index's platform list, and whether the descriptor is an index.
type distribution struct {
	Digest    string
	Platform  Platform
	Platforms []Platform
	IsIndex   bool
}

func (r *DockerRuntime) distribution(ctx context.Context, refStr string) (distribution, error) {
	res, err := r.api.DistributionInspect(ctx, refStr, client.DistributionInspectOptions{})
	if err != nil {
		if isRegistryNotFound(err) || errors.Is(err, errdefs.ErrUnauthenticated) {
			return distribution{}, newError(FailureKindImageNotFound, opResolve, "image not found", err)
		}
		return distribution{}, mapDaemonError(opResolve, FailureKindPullFailed, FailureKindImageNotFound, err)
	}
	desc := res.Descriptor
	out := distribution{Digest: desc.Digest.String(), IsIndex: isIndexMediaType(desc.MediaType)}
	if desc.Platform != nil {
		out.Platform = fromOCI(*desc.Platform)
	}
	for _, p := range res.Platforms {
		out.Platforms = append(out.Platforms, fromOCI(p))
	}
	return out, nil
}

func isIndexMediaType(mt string) bool {
	return strings.Contains(mt, "image.index") || strings.Contains(mt, "manifest.list")
}

func platformInList(want Platform, list []Platform) bool {
	for _, p := range list {
		if samePlatformLoose(want, p) {
			return true
		}
	}
	return false
}

// samePlatform is exact OS/Arch/Variant equality.
func samePlatform(a, b Platform) bool { return a == b }

// samePlatformLoose matches OS+Arch, with Variant compared only when the
// request specifies one (registries frequently omit it).
func samePlatformLoose(want, have Platform) bool {
	if want.OS != have.OS || want.Arch != have.Arch {
		return false
	}
	return want.Variant == "" || want.Variant == have.Variant
}

func fromOCI(p ocispec.Platform) Platform {
	return Platform{OS: p.OS, Arch: p.Architecture, Variant: p.Variant}
}

func toOCI(p Platform) ocispec.Platform {
	return ocispec.Platform{OS: p.OS, Architecture: p.Arch, Variant: p.Variant}
}

func withDigest(named reference.Named, digest string) (string, error) {
	// The digest must already be a lowercase sha256; the pinned reference is
	// canonical only then. Named.Name() is the bare repository (no
	// tag/digest), so the pinned reference is the pure name@digest form,
	// never name:tag@digest.
	if !isSHA256Digest(digest) {
		return "", fmt.Errorf("digest is not a lowercase sha256 digest")
	}
	repo, err := reference.ParseNormalizedNamed(named.Name())
	if err != nil {
		return "", err
	}
	pinned, err := reference.WithDigest(repo, godigest.Digest(digest))
	if err != nil {
		return "", err
	}
	return pinned.String(), nil
}

// pullAndInspect resolves an index descriptor to the child manifest digest
// for platform by pulling that platform and reading the digest back. The
// returned resolution is fully validated: the inspected platform must match
// the requested one (never silently overwritten), and the digest must come
// from a repository digest entry for the resolved repository — never from an
// arbitrary first entry.
func (r *DockerRuntime) pullAndInspect(ctx context.Context, named reference.Named, platform Platform) (ResolvedImage, error) {
	var platforms []ocispec.Platform
	if platform.OS != "" {
		platforms = []ocispec.Platform{toOCI(platform)}
	}
	resp, err := r.api.ImagePull(ctx, named.String(), client.ImagePullOptions{Platforms: platforms})
	if err != nil {
		return ResolvedImage{}, mapDaemonError(opPull, FailureKindPullFailed, FailureKindImageNotFound, err)
	}
	waitErr := resp.Wait(ctx)
	_ = resp.Close()
	if waitErr != nil {
		return ResolvedImage{}, mapDaemonError(opPull, FailureKindPullFailed, FailureKindImageNotFound, waitErr)
	}

	insp, err := r.api.ImageInspect(ctx, named.String())
	if err != nil {
		return ResolvedImage{}, mapDaemonError(opPull, FailureKindPullFailed, FailureKindImageNotFound, err)
	}
	img := insp.InspectResponse
	inspected := Platform{OS: img.Os, Arch: img.Architecture, Variant: img.Variant}
	resolvedPlatform, err := reconcileInspectedPlatform(platform, inspected)
	if err != nil {
		return ResolvedImage{}, err
	}
	repo := named.Name()
	digest, err := selectRepoDigest(img.RepoDigests, repo)
	if err != nil {
		return ResolvedImage{}, err
	}
	pinned, err := withDigest(named, digest)
	if err != nil {
		return ResolvedImage{}, newError(FailureKindInvalidSpec, opResolve, "invalid resolved digest", err)
	}
	resolved := ResolvedImage{Reference: pinned, Digest: digest, Platform: resolvedPlatform}
	if err := resolved.Validate(); err != nil {
		return ResolvedImage{}, err
	}
	return resolved, nil
}

// reconcileInspectedPlatform decides which platform the pulled image is. A
// daemon that reports nothing is only acceptable when the caller asked for a
// specific platform (the request stands in); a daemon that reports a platform
// must report it completely and consistently, else the pull cannot be
// verified. A reported platform that conflicts with the request is
// PLATFORM_MISMATCH.
func reconcileInspectedPlatform(requested, inspected Platform) (Platform, error) {
	if inspected == (Platform{}) {
		if requested.OS != "" {
			return requested, nil
		}
		return Platform{}, newError(FailureKindPullFailed, opPull, "pulled image does not report a platform", nil)
	}
	if err := platformError(inspected, true); err != nil {
		return Platform{}, newError(FailureKindPullFailed, opPull, "pulled image reports a malformed platform", err)
	}
	if requested.OS != "" && !samePlatformLoose(requested, inspected) {
		return Platform{}, newError(FailureKindPlatformMismatch, opPull, "pulled image is for a different platform", nil)
	}
	return inspected, nil
}

// selectRepoDigest picks the digest of repo from the daemon's RepoDigests
// list. Fail closed: every entry must be a canonical repo@digest reference
// with a sha256 digest — one malformed entry fails the whole resolution,
// even one for another repository. Only then is the entry for the resolved
// repository selected; if none exists, the resolution fails rather than
// pinning something unverifiable.
func selectRepoDigest(entries []string, repo string) (string, error) {
	type canonicalEntry struct {
		name   string
		digest string
	}
	parsed := make([]canonicalEntry, 0, len(entries))
	for _, entry := range entries {
		named, err := reference.ParseNormalizedNamed(entry)
		if err != nil {
			return "", newError(FailureKindPullFailed, opPull, "pulled image reports a malformed repository digest", nil)
		}
		canonical, ok := named.(reference.Canonical)
		if !ok {
			return "", newError(FailureKindPullFailed, opPull, "pulled image reports a malformed repository digest", nil)
		}
		digest := canonical.Digest().String()
		if !isSHA256Digest(digest) {
			return "", newError(FailureKindPullFailed, opPull, "pulled image reports a malformed repository digest", nil)
		}
		parsed = append(parsed, canonicalEntry{name: canonical.Name(), digest: digest})
	}
	for _, entry := range parsed {
		if entry.name == repo {
			return entry.digest, nil
		}
	}
	return "", newError(FailureKindPullFailed, opPull, "pulled image reports no digest for the resolved repository", nil)
}

// Pull implements Runtime: fetch the platform's image at the digest-pinned
// reference and return its verified resolution.
func (r *DockerRuntime) Pull(ctx context.Context, ref string, platform Platform) (ResolvedImage, error) {
	ctx = contextOrBackground(ctx)
	resolved, err := r.ResolveImage(ctx, ref, platform)
	if err != nil {
		return ResolvedImage{}, err
	}
	// ResolveImage's index path already pulled; a single-manifest result
	// still needs the fetch for later Create to succeed offline of the
	// registry. Pull the pinned reference (idempotent when present).
	var platforms []ocispec.Platform
	if platform.OS != "" {
		platforms = []ocispec.Platform{toOCI(platform)}
	}
	resp, err := r.api.ImagePull(ctx, resolved.Reference, client.ImagePullOptions{Platforms: platforms})
	if err != nil {
		return ResolvedImage{}, mapDaemonError(opPull, FailureKindPullFailed, FailureKindImageNotFound, err)
	}
	waitErr := resp.Wait(ctx)
	_ = resp.Close()
	if waitErr != nil {
		return ResolvedImage{}, mapDaemonError(opPull, FailureKindPullFailed, FailureKindImageNotFound, waitErr)
	}
	return resolved, nil
}

// Create implements Runtime. The spec is validated before any daemon
// contact; the image must already be digest-pinned by the caller.
func (r *DockerRuntime) Create(ctx context.Context, spec ContainerSpec) (Container, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return Container{}, classifyContext(opCreate, err)
	}
	if err := spec.Validate(); err != nil {
		return Container{}, err
	}
	pidsLimit := spec.PidsLimit
	options := client.ContainerCreateOptions{
		Config: &container.Config{
			Image:  spec.Image,
			Cmd:    spec.Command,
			User:   spec.UID,
			Env:    append([]string(nil), spec.Env...),
			Labels: maps.Clone(spec.Labels),
		},
		HostConfig: &container.HostConfig{Resources: container.Resources{
			Memory:    spec.MemoryLimitBytes,
			NanoCPUs:  nanoCPUs(spec.CPULimit),
			PidsLimit: &pidsLimit,
		}},
		Name: spec.Name,
	}
	options.HostConfig.ReadonlyRootfs = spec.ReadonlyRootfs
	options.HostConfig.CapDrop = append(options.HostConfig.CapDrop, spec.CapDrop...)
	if spec.NoNewPrivileges {
		options.HostConfig.SecurityOpt = append(options.HostConfig.SecurityOpt, "no-new-privileges:true")
	}
	options.HostConfig.Binds = append(options.HostConfig.Binds, spec.Binds...)
	options.HostConfig.Tmpfs = tmpfsOptions(spec.Tmpfs)
	switch spec.Network {
	case NetworkBridge:
		options.HostConfig.NetworkMode = container.NetworkMode(spec.NetworkAttachment)
	case NetworkNone, "":
		// Explicit none (validated): no network at all, never the daemon
		// default bridge.
		options.HostConfig.NetworkMode = container.NetworkMode("none")
	}
	res, err := r.api.ContainerCreate(ctx, options)
	if err != nil {
		return Container{}, mapDaemonError(opCreate, FailureKindCreateFailed, FailureKindCreateFailed, err)
	}
	name := spec.Name
	if name == "" {
		name = res.ID
	}
	return Container{ID: res.ID, Name: name, Image: spec.Image}, nil
}

func nanoCPUs(cpus float64) int64 {
	if cpus <= 0 {
		return 0
	}
	return int64(math.Round(cpus * 1e9))
}

// tmpfsOptions renders the bounded tmpfs mounts as the daemon's option map.
// The mount is read-write (the service must write its data directory) but
// never executable, and its owner is explicit so an unprivileged image user
// can write to it.
func tmpfsOptions(mounts []TmpfsMount) map[string]string {
	if len(mounts) == 0 {
		return nil
	}
	out := make(map[string]string, len(mounts))
	for _, mount := range mounts {
		out[mount.Path] = fmt.Sprintf(
			"rw,nosuid,nodev,noexec,size=%d,mode=%s,uid=%d,gid=%d",
			mount.SizeBytes, mount.Mode, mount.UID, mount.GID)
	}
	return out
}

// Start implements Runtime.
func (r *DockerRuntime) Start(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return classifyContext(opStart, err)
	}
	if _, err := r.api.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return mapDaemonError(opStart, FailureKindStartFailed, FailureKindStartFailed, err)
	}
	return nil
}

// Inspect implements Runtime, mapping the daemon state onto the neutral
// State.
func (r *DockerRuntime) Inspect(ctx context.Context, id string) (State, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return State{}, classifyContext(opInspect, err)
	}
	res, err := r.api.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return State{}, mapDaemonError(opInspect, FailureKindInspectFailed, FailureKindInspectFailed, err)
	}
	st := res.Container.State
	if st == nil {
		return State{}, newError(FailureKindInspectFailed, opInspect, "container has no state", nil)
	}
	out := State{
		Running:   st.Running,
		Paused:    st.Paused,
		Exited:    st.Status == "exited" || st.Status == "dead",
		OOMKilled: st.OOMKilled,
		ExitCode:  st.ExitCode,
	}
	// An address is reported only when the container has exactly one
	// attachment: with zero or several, the caller cannot attribute it to
	// the per-run bridge, and guessing would be worse than an empty value.
	if settings := res.Container.NetworkSettings; settings != nil && len(settings.Networks) == 1 {
		for _, endpoint := range settings.Networks {
			if endpoint != nil && endpoint.IPAddress.IsValid() {
				out.NetworkAddress = endpoint.IPAddress.String()
			}
		}
	}
	return out, nil
}

// Stop implements Runtime with the caller's grace period in seconds.
func (r *DockerRuntime) Stop(ctx context.Context, id string, timeout time.Duration) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return classifyContext(opStop, err)
	}
	// Round up: truncating a sub-second grace period to zero seconds would
	// hand the daemon a different (default or immediate) deadline than the
	// caller asked for. A negative duration is a caller error, clamped to zero.
	seconds := int(math.Ceil(timeout.Seconds()))
	if seconds < 0 {
		seconds = 0
	}
	if _, err := r.api.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &seconds}); err != nil {
		return mapDaemonError(opStop, FailureKindStopFailed, FailureKindStopFailed, err)
	}
	return nil
}

// InspectVolume implements Runtime.
func (r *DockerRuntime) InspectVolume(ctx context.Context, id string) (Volume, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return Volume{}, classifyContext(opInspect, err)
	}
	res, err := r.api.VolumeInspect(ctx, id, client.VolumeInspectOptions{})
	if err != nil {
		return Volume{}, mapDaemonError(opInspect, FailureKindInspectFailed, FailureKindInspectFailed, err)
	}
	return Volume{ID: res.Volume.Name, Name: res.Volume.Name}, nil
}

// RemoveVolume implements Runtime.
func (r *DockerRuntime) RemoveVolume(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return classifyContext(opRemove, err)
	}
	if _, err := r.api.VolumeRemove(ctx, id, client.VolumeRemoveOptions{Force: true}); err != nil {
		return mapDaemonError(opRemove, FailureKindRemoveFailed, FailureKindRemoveFailed, err)
	}
	return nil
}

// CreateNetwork implements Runtime.
func (r *DockerRuntime) CreateNetwork(ctx context.Context, name string, opts NetworkOptions) (Network, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return Network{}, classifyContext(opNetworkCreate, err)
	}
	if strings.TrimSpace(name) == "" {
		return Network{}, newError(FailureKindInvalidSpec, opNetworkCreate, "network name is required", nil)
	}
	if err := opts.Validate(); err != nil {
		return Network{}, err
	}
	res, err := r.api.NetworkCreate(ctx, name, client.NetworkCreateOptions{
		Driver:   "bridge",
		Internal: opts.Internal,
		Labels:   maps.Clone(opts.Labels),
	})
	if err != nil {
		return Network{}, mapDaemonError(opNetworkCreate, FailureKindCreateFailed, FailureKindCreateFailed, err)
	}
	return Network{ID: res.ID, Name: name, Internal: opts.Internal}, nil
}

// InspectNetwork implements Runtime.
func (r *DockerRuntime) InspectNetwork(ctx context.Context, id string) (Network, error) {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return Network{}, classifyContext(opInspect, err)
	}
	res, err := r.api.NetworkInspect(ctx, id, client.NetworkInspectOptions{})
	if err != nil {
		return Network{}, mapDaemonError(opInspect, FailureKindInspectFailed, FailureKindInspectFailed, err)
	}
	return Network{ID: res.Network.ID, Name: res.Network.Name, Internal: res.Network.Internal}, nil
}

// RemoveNetwork implements Runtime.
func (r *DockerRuntime) RemoveNetwork(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return classifyContext(opNetworkRemove, err)
	}
	if _, err := r.api.NetworkRemove(ctx, id, client.NetworkRemoveOptions{}); err != nil {
		return mapDaemonError(opNetworkRemove, FailureKindRemoveFailed, FailureKindRemoveFailed, err)
	}
	return nil
}

// Remove implements Runtime. Removal is forced: it deletes the container
// (running or not), which is the semantics cleanup paths need; callers that
// want a graceful shutdown Stop first.
func (r *DockerRuntime) Remove(ctx context.Context, id string) error {
	ctx = contextOrBackground(ctx)
	if err := ctx.Err(); err != nil {
		return classifyContext(opRemove, err)
	}
	if _, err := r.api.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
		return mapDaemonError(opRemove, FailureKindRemoveFailed, FailureKindRemoveFailed, err)
	}
	return nil
}
