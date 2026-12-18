// Package sandbox is the hardened-workload policy layer (ADR-8, ADR 0011):
// it compiles an untrusted workload description into a locked-down
// oci.ContainerSpec. Every hardening requirement is a field the validator
// can see; a spec that asks for less isolation than the policy minimum is
// refused before it ever reaches the runtime. The package imports only
// internal/domain and internal/oci (registered in the arch layering
// allowlist) and never executes or contacts a daemon.
package sandbox

import (
	"strings"

	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Operation name for classified sandbox failures.
const opValidate = "sandbox validate"

// NetworkAttachment selects how a workload reaches the network.
type NetworkAttachment string

const (
	// NetworkNone attaches no network at all: the workload cannot reach
	// the DB peer or anything else. The default for untrusted code.
	NetworkNone NetworkAttachment = "none"
	// NetworkInternalBridge attaches the workload to the run's internal
	// bridge (no egress; the DB peer is the only reachable peer, M5).
	NetworkInternalBridge NetworkAttachment = "internal-bridge"
)

// Spec is the untrusted workload description. Fields default to the most
// restrictive reading: anything the caller does not explicitly set is
// validated against the policy minimum, not silently hardened.
type Spec struct {
	// Image is the canonical digest-pinned reference
	// (ResolvedImage.Reference): repository@sha256:<64 lowercase hex>.
	// Tag-only and non-normalized references are refused: pinning is a
	// policy requirement.
	Image string
	// Name is the container name; empty lets the daemon assign one.
	Name string
	// Command overrides the image entrypoint; nil keeps the image default.
	Command []string
	// UID is the numeric unprivileged user ("1000" or "1000:1000").
	// Empty or root (0) is refused — workloads never run as root.
	UID string
	// MemoryLimitBytes, CPULimit, PidsLimit bound the workload; zero means
	// daemon default, which Validate rejects: bounds are mandatory.
	MemoryLimitBytes int64
	CPULimit         float64
	PidsLimit        int64
	// Network selects the attachment. NetworkNone (zero) is the default.
	Network NetworkAttachment
	// NetworkName is the internal bridge name; required iff Network is
	// NetworkInternalBridge, refused otherwise.
	NetworkName string
	// Binds are host/volume mounts. The policy refuses all of them: a
	// workload with a host bind is not sandboxed (ADR-8).
	Binds []string
	// AllowSocketMount is a policy override request: setting it true is
	// always refused (the daemon socket is never inside a workload).
	AllowSocketMount bool
	// AllowHostBind likewise: host bind mounts are never permitted.
	AllowHostBind bool
	// Privileged requests a privileged container; always refused.
	Privileged bool
	// ReadonlyRootfs is the caller's requested rootfs posture; the policy
	// requires true — a spec asking for writable rootfs is refused.
	ReadonlyRootfs bool
}

// Validate enforces the ADR-8 policy minimum. Every refusal is
// INVALID_SPEC: a policy violation is a caller bug, detected before any
// daemon contact, and each rule is mutation-tested. The compiled spec is
// always at least this strict regardless of what the caller asked for.
func (s Spec) Validate() error {
	if !oci.IsPinnedImageReference(s.Image) {
		return invalid("sandbox image must be a canonical digest-pinned reference (repository@sha256:<64 lowercase hex>)")
	}
	if s.UID == "" || isRootUID(s.UID) {
		return invalid("sandbox workload must run as a non-root numeric uid")
	}
	if !isNumericUser(s.UID) {
		return invalid("sandbox uid must be numeric (uid[:gid])")
	}
	if s.MemoryLimitBytes <= 0 || s.CPULimit <= 0 || s.PidsLimit <= 0 {
		return invalid("sandbox workload requires positive memory, cpu, and pids bounds")
	}
	if !s.ReadonlyRootfs {
		return invalid("sandbox workload requires a read-only rootfs")
	}
	if len(s.Binds) > 0 || s.AllowHostBind {
		return invalid("sandbox policy forbids host bind mounts")
	}
	if s.AllowSocketMount {
		return invalid("sandbox policy forbids mounting the container daemon socket")
	}
	if s.Privileged {
		return invalid("sandbox policy forbids privileged containers")
	}
	switch s.Network {
	case "", NetworkNone: // the zero value means none: never a daemon default
		if s.NetworkName != "" {
			return invalid("network none cannot name a bridge")
		}
	case NetworkInternalBridge:
		if strings.TrimSpace(s.NetworkName) == "" {
			return invalid("internal-bridge network requires a bridge name")
		}
	default:
		return invalid("sandbox network mode is not recognised")
	}
	for _, arg := range s.Command {
		if arg == "" {
			return invalid("sandbox command has an empty argument")
		}
	}
	return nil
}

func invalid(detail string) error {
	return &oci.Error{Kind: oci.FailureKindInvalidSpec, Op: opValidate, Detail: detail}
}

// isRootUID reports whether a numeric uid string denotes root (uid part 0).
func isRootUID(uid string) bool {
	parts := strings.Split(uid, ":")
	if len(parts) == 0 {
		return false
	}
	// "0", "00", "0:0" are root; any non-numeric part is not root here
	// (the numeric check refuses it separately).
	for _, ch := range parts[0] {
		if ch != '0' {
			return false
		}
	}
	return parts[0] != ""
}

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

// Compile validates the spec and emits the locked-down container spec:
// digest-pinned image, unprivileged numeric UID, cap-drop ALL,
// no-new-privileges, read-only rootfs, no binds, explicit bounds, and
// network none (default) or the named internal bridge. Compile never
// relaxes: a spec that passed Validate compiles to exactly this shape.
func Compile(s Spec) (oci.ContainerSpec, error) {
	if err := s.Validate(); err != nil {
		return oci.ContainerSpec{}, err
	}
	out := oci.ContainerSpec{
		Image:            s.Image,
		Name:             s.Name,
		Command:          s.Command,
		UID:              s.UID,
		ReadonlyRootfs:   true,
		CapDrop:          []string{"ALL"},
		NoNewPrivileges:  true,
		MemoryLimitBytes: s.MemoryLimitBytes,
		CPULimit:         s.CPULimit,
		PidsLimit:        s.PidsLimit,
	}
	switch s.Network {
	case NetworkInternalBridge:
		out.Network = oci.NetworkBridge
		out.NetworkAttachment = s.NetworkName
	case NetworkNone, "":
		out.Network = oci.NetworkNone
	}
	if err := out.Validate(); err != nil {
		return oci.ContainerSpec{}, err
	}
	return out, nil
}
