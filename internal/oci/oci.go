// Package oci is the container-runtime boundary of the execution layer: a
// minimal, daemon-neutral contract (image resolution, container lifecycle,
// state inspection) with a frozen failure taxonomy (ADR 0007, ADR 0010).
//
// The package never executes processes — the daemon API is the only
// transport — and it never returns a compatibility verdict. Callers pin
// images by digest and verify them through ResolveImage; cleanup and
// verification go through the same Runtime. The Docker adapter lives beside
// this contract in the same package; tests drive FakeRuntime.
package oci

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/distribution/reference"
)

// Stable operation names for classified failures.
const (
	opBase          = "oci"
	opResolve       = "oci resolve-image"
	opPull          = "oci pull-image"
	opCreate        = "oci create-container"
	opStart         = "oci start-container"
	opInspect       = "oci inspect-container"
	opStop          = "oci stop-container"
	opRemove        = "oci remove-container"
	opNetworkCreate = "oci create-network"
	opNetworkRemove = "oci remove-network"
	sha256Algo      = "sha256:"
	sha256Hex       = 64 // hex characters in a sha256 digest
)

// Platform identifies one OS/architecture(/variant) image manifest.
type Platform struct {
	OS      string
	Arch    string
	Variant string
}

// maxImageReferenceLen bounds a digest-pinned reference. Registry paths are
// capped well below this; anything longer is not a reference we recognize.
const maxImageReferenceLen = 512

// maxPlatformTokenLen bounds one platform token (os/arch/variant).
const maxPlatformTokenLen = 32

// ResolvedImage is one image reference resolved to a verified digest and
// platform. Reference is the canonical digest-pinned form
// ("repo@sha256:<64 lowercase hex>") once resolution has run; Digest is the
// selected manifest's digest ("sha256:<64 lowercase hex>").
type ResolvedImage struct {
	Reference string
	Digest    string
	Platform  Platform
}

// Validate reports whether the resolution is well-formed: a sha256 digest of
// the right shape, a canonical digest-pinned reference that matches it, and a
// well-formed platform identity. A malformed resolution must never be handed
// to container creation.
func (r ResolvedImage) Validate() error {
	if !isSHA256Digest(r.Digest) {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image has no valid sha256 digest", nil)
	}
	if !IsPinnedImageReference(r.Reference) {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image reference is not a canonical digest-pinned reference", nil)
	}
	if pinnedDigest(r.Reference) != r.Digest {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image reference does not match its digest", nil)
	}
	if err := platformError(r.Platform, true); err != nil {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image platform is malformed", nil)
	}
	return nil
}

// pinnedDigest returns the digest portion of a canonical pinned reference.
// Callers must have already accepted the reference through
// IsPinnedImageReference.
func pinnedDigest(ref string) string {
	return ref[strings.LastIndexByte(ref, '@')+1:]
}

// IsPinnedImageReference reports whether s is a canonical digest-pinned
// reference: a normalized lowercase repository (registry included, no tag)
// followed by "@sha256:" and exactly 64 lowercase hex characters. Anything
// else — unpinned tags, tag+digest, sha512 or truncated/uppercase digests,
// non-normalized repositories, surrounding whitespace, control characters —
// is refused. This is the single image-pinning rule for the OCI boundary;
// the domain layer mirrors it stdlib-only in internal/domain.
func IsPinnedImageReference(s string) bool {
	if len(s) == 0 || len(s) > maxImageReferenceLen {
		return false
	}
	named, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return false
	}
	// ParseNormalizedNamed normalizes (alpine -> docker.io/library/alpine,
	// index.docker.io -> docker.io, ...): the input is canonical only if it
	// already equals its normalization.
	if named.String() != s {
		return false
	}
	// Reject name:tag@digest; only name@digest is a pin.
	if _, tagged := named.(reference.Tagged); tagged {
		return false
	}
	digested, ok := named.(reference.Digested)
	if !ok {
		return false
	}
	return isSHA256Digest(digested.Digest().String())
}

// isSHA256Digest reports whether d is exactly "sha256:" plus 64 lowercase
// hex characters.
func isSHA256Digest(d string) bool {
	if !strings.HasPrefix(d, sha256Algo) {
		return false
	}
	hexPart := d[len(sha256Algo):]
	if len(hexPart) != sha256Hex {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isPlatformToken reports whether s is a well-formed platform token: 1-32
// ASCII lowercase alphanumerics, optionally joined by single '.', '_' or '-'
// separators between alphanumerics.
func isPlatformToken(s string) bool {
	if len(s) == 0 || len(s) > maxPlatformTokenLen {
		return false
	}
	isAlnum := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isAlnum(c) {
			continue
		}
		if (c == '.' || c == '_' || c == '-') && i > 0 && i < len(s)-1 && isAlnum(s[i-1]) && isAlnum(s[i+1]) {
			continue
		}
		return false
	}
	return true
}

// platformError classifies p. A zero Platform is accepted only when required
// is false (the "any platform" request sentinel); otherwise both OS and Arch
// are mandatory and every token must be well-formed.
func platformError(p Platform, required bool) error {
	if p == (Platform{}) {
		if required {
			return newError(FailureKindInvalidSpec, opResolve, "platform requires an os and an arch", nil)
		}
		return nil
	}
	if !isPlatformToken(p.OS) || !isPlatformToken(p.Arch) {
		return newError(FailureKindInvalidSpec, opResolve, "platform tokens are malformed", nil)
	}
	if p.Variant != "" && !isPlatformToken(p.Variant) {
		return newError(FailureKindInvalidSpec, opResolve, "platform variant is malformed", nil)
	}
	return nil
}

// NetworkMode is the daemon-neutral network attachment for a container.
// The zero value is an explicit restriction, never a daemon default.
type NetworkMode string

const (
	// NetworkNone attaches no network: the container cannot reach anything,
	// including its DB peer. This is the sandbox default (ADR-8).
	NetworkNone NetworkMode = "none"
	// NetworkBridge attaches the container to the named per-run bridge.
	NetworkBridge NetworkMode = "bridge"
)

// ContainerSpec is the minimal explicit input to container creation. Image
// must be digest-pinned (a ResolvedImage.Reference); zero bounds mean
// "daemon default". Command overrides the image's entrypoint arguments;
// nil keeps the image default.
type ContainerSpec struct {
	// Image is the digest-pinned reference to create from.
	Image string
	// Name is the container name; empty lets the daemon assign one.
	Name string
	// Command overrides the image's entrypoint arguments; nil keeps the
	// image default.
	Command []string

	// Hardening (M3 sandbox compile sets these): the runtime refuses to
	// guess. UID must be a numeric unprivileged user ("1000", "1000:1000"),
	// ReadonlyRootfs makes the root filesystem immutable, CapDrop governs
	// Linux capabilities (nil = daemon default; the sandbox passes "ALL"),
	// NoNewPrivileges sets no_new_privs, Binds are host/volume mounts
	// (the sandbox validator requires empty), Network is the attachment.
	UID               string
	ReadonlyRootfs    bool
	CapDrop           []string
	NoNewPrivileges   bool
	Binds             []string
	Network           NetworkMode
	NetworkAttachment string // bridge name when Network == NetworkBridge

	MemoryLimitBytes int64
	CPULimit         float64
	PidsLimit        int64

	// Env is the ordered environment for the trusted service path
	// ("NAME=value"). Values can be credentials, so nothing in this package
	// ever renders them: errors name the defect, never the entry.
	Env []string
	// Tmpfs are bounded memory-backed mounts. The sandbox path uses none;
	// the trusted database service keeps PGDATA here.
	Tmpfs []TmpfsMount
	// Labels are deterministic resource labels for identification only.
	Labels map[string]string
}

// TmpfsMount is one memory-backed mount. Path must be a clean absolute POSIX
// path; SizeBytes must be positive; Mode is an octal permission string. UID
// and GID are the mount owner, so an unprivileged image user can write to it.
type TmpfsMount struct {
	Path      string
	SizeBytes int64
	Mode      string
	UID       uint32
	GID       uint32
}

// maxCommandArgLen bounds one command argument; a spec is caller input, so
// it is validated like every other unbounded string before daemon contact.
const maxCommandArgLen = 4 << 10

// Validate reports whether the spec is admissible. An empty or non-pinned
// image, a negative bound, a malformed command, or a malformed hardening
// field is a caller bug classified INVALID_SPEC, detected before any daemon
// contact. The image must be a canonical digest-pinned reference (see
// IsPinnedImageReference); anything else is refused.
func (s ContainerSpec) Validate() error {
	if strings.TrimSpace(s.Image) == "" {
		return newError(FailureKindInvalidSpec, opCreate, "container spec has no image", nil)
	}
	if !IsPinnedImageReference(s.Image) {
		return newError(FailureKindInvalidSpec, opCreate, "container spec image must be a canonical digest-pinned reference (repository@sha256:<64 lowercase hex>)", nil)
	}
	if s.MemoryLimitBytes < 0 || s.CPULimit < 0 || s.PidsLimit < 0 {
		return newError(FailureKindInvalidSpec, opCreate, "container spec has a negative resource bound", nil)
	}
	for _, arg := range s.Command {
		if arg == "" || len(arg) > maxCommandArgLen {
			return newError(FailureKindInvalidSpec, opCreate, "container spec has a malformed command argument", nil)
		}
	}
	if s.UID != "" && !isNumericUser(s.UID) {
		return newError(FailureKindInvalidSpec, opCreate, "container spec user must be numeric (uid[:gid])", nil)
	}
	for _, capDrop := range s.CapDrop {
		if capDrop == "" || len(capDrop) > maxCapLen {
			return newError(FailureKindInvalidSpec, opCreate, "container spec has a malformed capability", nil)
		}
	}
	if err := s.validateNetwork(); err != nil {
		return err
	}
	for _, bind := range s.Binds {
		if bind == "" || len(bind) > maxBindLen {
			return newError(FailureKindInvalidSpec, opCreate, "container spec has a malformed mount", nil)
		}
	}
	if err := validateEnv(s.Env, opCreate); err != nil {
		return err
	}
	if err := validateTmpfs(s.Tmpfs, opCreate); err != nil {
		return err
	}
	return validateLabels(s.Labels, opCreate)
}

const (
	maxCapLen  = 64
	maxBindLen = 8 << 10

	// Service-path bounds. Every one is fixed: an unbounded environment,
	// mount, or label set reaches the daemon and the container config.
	maxEnvEntries    = 32
	maxEnvNameLen    = 128
	maxEnvValueLen   = 4 << 10
	maxEnvTotalBytes = 16 << 10
	maxTmpfsMounts   = 8
	maxTmpfsPathLen  = 4096
	maxTmpfsSize     = 1 << 40
	maxLabelEntries  = 16
	maxLabelKeyLen   = 128
	maxLabelValueLen = 512
)

// validateEnv classifies environment entries. Names are POSIX-shaped,
// duplicates are refused (the daemon would silently keep the last one), values
// are printable and bounded, and the whole set has a byte bound. Error details
// never include a name or a value: values can be credentials.
func validateEnv(env []string, op string) error {
	if len(env) > maxEnvEntries {
		return newError(FailureKindInvalidSpec, op, "container spec has too many environment entries", nil)
	}
	seen := make(map[string]struct{}, len(env))
	total := 0
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" || len(name) > maxEnvNameLen {
			return newError(FailureKindInvalidSpec, op, "container spec has a malformed environment entry", nil)
		}
		for i, ch := range name {
			switch {
			case ch == '_', ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z':
			case ch >= '0' && ch <= '9' && i > 0:
			default:
				return newError(FailureKindInvalidSpec, op, "container spec environment name is malformed", nil)
			}
		}
		if len(value) > maxEnvValueLen || containsControl(value) {
			return newError(FailureKindInvalidSpec, op, "container spec environment value is malformed", nil)
		}
		if _, dup := seen[name]; dup {
			return newError(FailureKindInvalidSpec, op, "container spec has a duplicate environment name", nil)
		}
		seen[name] = struct{}{}
		total += len(entry)
		if total > maxEnvTotalBytes {
			return newError(FailureKindInvalidSpec, op, "container spec environment is out of bounds", nil)
		}
	}
	return nil
}

// validateTmpfs classifies tmpfs mounts: clean absolute paths, no duplicates or
// overlaps (an overlap makes the daemon's mount order significant), positive
// bounded sizes, and an explicit octal mode.
func validateTmpfs(mounts []TmpfsMount, op string) error {
	if len(mounts) > maxTmpfsMounts {
		return newError(FailureKindInvalidSpec, op, "container spec has too many tmpfs mounts", nil)
	}
	seen := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		if mount.Path == "" || len(mount.Path) > maxTmpfsPathLen ||
			!strings.HasPrefix(mount.Path, "/") || path.Clean(mount.Path) != mount.Path || mount.Path == "/" {
			return newError(FailureKindInvalidSpec, op, "container spec tmpfs path is not clean and absolute", nil)
		}
		if mount.SizeBytes <= 0 || mount.SizeBytes > maxTmpfsSize {
			return newError(FailureKindInvalidSpec, op, "container spec tmpfs size is out of bounds", nil)
		}
		if !isOctalMode(mount.Mode) {
			return newError(FailureKindInvalidSpec, op, "container spec tmpfs mode is not octal", nil)
		}
		for _, existing := range seen {
			if mount.Path == existing ||
				strings.HasPrefix(mount.Path, existing+"/") ||
				strings.HasPrefix(existing, mount.Path+"/") {
				return newError(FailureKindInvalidSpec, op, "container spec tmpfs paths overlap", nil)
			}
		}
		seen = append(seen, mount.Path)
	}
	return nil
}

func isOctalMode(mode string) bool {
	if len(mode) < 3 || len(mode) > 4 {
		return false
	}
	for _, ch := range mode {
		if ch < '0' || ch > '7' {
			return false
		}
	}
	return true
}

// validateLabels classifies identification labels. Keys are lowercase resource
// names; values are printable and bounded.
func validateLabels(labels map[string]string, op string) error {
	if len(labels) > maxLabelEntries {
		return newError(FailureKindInvalidSpec, op, "resource has too many labels", nil)
	}
	for key, value := range labels {
		if key == "" || len(key) > maxLabelKeyLen || len(value) > maxLabelValueLen || containsControl(value) {
			return newError(FailureKindInvalidSpec, op, "resource label is out of bounds", nil)
		}
		for _, ch := range key {
			switch {
			case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '.', ch == '_', ch == '-':
			default:
				return newError(FailureKindInvalidSpec, op, "resource label key is malformed", nil)
			}
		}
	}
	return nil
}

func containsControl(s string) bool {
	for _, ch := range s {
		if ch < 0x20 || ch == 0x7f {
			return true
		}
	}
	return false
}

// isNumericUser reports whether s is "uid" or "uid:gid" with numeric parts
// (range-checked later by the daemon; named users are refused here because
// the sandbox contract requires unprivileged numeric identity).
func isNumericUser(s string) bool {
	parts := strings.Split(s, ":")
	if len(parts) > 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, ch := range p {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}
	return true
}

func (s ContainerSpec) validateNetwork() error {
	switch s.Network {
	case "", NetworkNone: // the zero value means none: never a daemon default
		if s.NetworkAttachment != "" {
			return newError(FailureKindInvalidSpec, opCreate, "network none cannot name an attachment", nil)
		}
	case NetworkBridge:
		if strings.TrimSpace(s.NetworkAttachment) == "" {
			return newError(FailureKindInvalidSpec, opCreate, "network bridge requires an attachment name", nil)
		}
	default:
		return newError(FailureKindInvalidSpec, opCreate, "container spec network mode is not recognised", nil)
	}
	return nil
}

// Container identifies one created (not yet necessarily started) container.
type Container struct {
	ID    string
	Name  string
	Image string
}

// Volume identifies one named volume. Daemon volumes have no second id —
// the name is the identity.
type Volume struct {
	ID   string
	Name string
}

// Network identifies one daemon network. Internal networks have no route
// outbound: workloads on them can reach only attached peers (ADR-8).
type Network struct {
	ID       string
	Name     string
	Internal bool
}

// NetworkOptions carries network creation intent. The sandbox compile
// path uses Internal bridges exclusively; Labels are identification only.
type NetworkOptions struct {
	Internal bool
	Labels   map[string]string
}

// Validate classifies malformed network options before daemon contact.
func (o NetworkOptions) Validate() error {
	return validateLabels(o.Labels, opNetworkCreate)
}

// State is the daemon-neutral container state. Readiness in M2 means
// Running — container-state readiness only; an in-container probe seam may
// refine it later without changing this type.
type State struct {
	Running   bool
	Paused    bool
	Exited    bool
	OOMKilled bool
	ExitCode  int
	// NetworkAddress is the container's address on its single attached
	// network. It is empty when the container has no attachment or more
	// than one: the service expects exactly one and refuses an address it
	// cannot attribute.
	NetworkAddress string
}

// Ready reports whether the container is up: running and not exited.
func (s State) Ready() bool { return s.Running && !s.Exited }

// Runtime is the container-runtime boundary. Every operation is bounded by
// ctx and fails with a classified *Error (see FailureKind). Implementations
// must never execute host processes to satisfy it.
type Runtime interface {
	// ResolveImage resolves ref to a digest and platform without pulling:
	// index manifest, then the child manifest for platform. The digest
	// procedure (ADR 0010) is: resolve twice and compare — a changed digest
	// is DIGEST_MISMATCH, a missing platform is PLATFORM_MISMATCH.
	ResolveImage(ctx context.Context, ref string, platform Platform) (ResolvedImage, error)
	// Pull fetches ref's image and returns its verified resolution.
	Pull(ctx context.Context, ref string, platform Platform) (ResolvedImage, error)
	// Create makes a container from a validated, digest-pinned spec.
	Create(ctx context.Context, spec ContainerSpec) (Container, error)
	// Start starts the container.
	Start(ctx context.Context, id string) error
	// Inspect reports the container's current state.
	Inspect(ctx context.Context, id string) (State, error)
	// Stop asks the container to exit, bounding the grace period by timeout.
	Stop(ctx context.Context, id string, timeout time.Duration) error
	// Remove deletes the container.
	Remove(ctx context.Context, id string) error
	// InspectVolume reports whether the named volume exists. Absence is an
	// INSPECT_FAILED error wrapping the not-found cause (see IsNotFound);
	// creation is out of contract here — volumes are created by their
	// owners (M5) and only verified/removed by cleanup paths.
	InspectVolume(ctx context.Context, id string) (Volume, error)
	// RemoveVolume deletes the named volume.
	RemoveVolume(ctx context.Context, id string) error
	// CreateNetwork creates a bridge network with the given name and
	// options. Sandbox bridges are Internal (no egress).
	CreateNetwork(ctx context.Context, name string, opts NetworkOptions) (Network, error)
	// InspectNetwork reports whether the network exists. Absence is an
	// INSPECT_FAILED error wrapping the not-found cause (see IsNotFound).
	InspectNetwork(ctx context.Context, id string) (Network, error)
	// RemoveNetwork deletes the network.
	RemoveNetwork(ctx context.Context, id string) error
}
