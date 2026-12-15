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
	"encoding/hex"
	"strings"
	"time"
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

// ResolvedImage is one image reference resolved to a verified digest and
// platform. Reference is the canonical digest-pinned form
// ("repo@sha256:<digest>") once resolution has run; Digest is the selected
// manifest's digest ("sha256:<64 hex>").
type ResolvedImage struct {
	Reference string
	Digest    string
	Platform  Platform
}

// Validate reports whether the resolution is well-formed: a sha256 digest of
// the right shape and a non-empty platform identity. A malformed resolution
// must never be handed to container creation.
func (r ResolvedImage) Validate() error {
	if !isSHA256Digest(r.Digest) {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image has no valid sha256 digest", nil)
	}
	if r.Platform.OS == "" || r.Platform.Arch == "" {
		return newError(FailureKindInvalidSpec, opResolve, "resolved image has no platform identity", nil)
	}
	return nil
}

func isSHA256Digest(d string) bool {
	if !strings.HasPrefix(d, sha256Algo) {
		return false
	}
	hexPart := strings.TrimPrefix(d, sha256Algo)
	if len(hexPart) != sha256Hex {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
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
}

// maxCommandArgLen bounds one command argument; a spec is caller input, so
// it is validated like every other unbounded string before daemon contact.
const maxCommandArgLen = 4 << 10

// Validate reports whether the spec is admissible. An empty image, a
// negative bound, a malformed command, or a malformed hardening field is a
// caller bug classified INVALID_SPEC, detected before any daemon contact.
func (s ContainerSpec) Validate() error {
	if strings.TrimSpace(s.Image) == "" {
		return newError(FailureKindInvalidSpec, opCreate, "container spec has no image", nil)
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
	return nil
}

const (
	maxCapLen  = 64
	maxBindLen = 8 << 10
)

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
// path uses Internal bridges exclusively.
type NetworkOptions struct {
	Internal bool
}

// Validate reports whether the options are admissible.
func (o NetworkOptions) Validate() error { return nil }

// State is the daemon-neutral container state. Readiness in M2 means
// Running — container-state readiness only; an in-container probe seam may
// refine it later without changing this type.
type State struct {
	Running   bool
	Paused    bool
	Exited    bool
	OOMKilled bool
	ExitCode  int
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
