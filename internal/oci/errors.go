package oci

import (
	"context"
	"errors"

	"github.com/containerd/errdefs"

	"github.com/dhjohan/skewdeploy/internal/redact"
)

// FailureKind is the frozen OCI failure taxonomy (ADR 0007): a compatibility
// surface. Every other package owns its own vocabulary and carries this kind
// as an attribute where one exists. Adding or renaming a kind requires an
// ADR — the set is closed, and IsValid is the exhaustiveness check.
type FailureKind string

const (
	// FailureKindDaemonUnavailable means the container daemon could not be
	// reached at all (socket missing, connection refused).
	FailureKindDaemonUnavailable FailureKind = "DAEMON_UNAVAILABLE"
	// FailureKindImageNotFound means the resolved reference does not exist.
	FailureKindImageNotFound FailureKind = "IMAGE_NOT_FOUND"
	// FailureKindPullFailed means the image pull failed for a reason other
	// than absence (network, registry, auth).
	FailureKindPullFailed FailureKind = "PULL_FAILED"
	// FailureKindDigestMismatch means a re-resolution produced a different
	// digest than the pinned one (the stale-image-pin scar).
	FailureKindDigestMismatch FailureKind = "DIGEST_MISMATCH"
	// FailureKindPlatformMismatch means no manifest exists for the requested
	// platform.
	FailureKindPlatformMismatch FailureKind = "PLATFORM_MISMATCH"
	// FailureKindInvalidSpec means the caller supplied an invalid spec
	// (no image, negative bounds). It is a caller bug, not daemon state.
	FailureKindInvalidSpec FailureKind = "INVALID_SPEC"
	// FailureKindCreateFailed means the daemon refused container creation.
	FailureKindCreateFailed FailureKind = "CREATE_FAILED"
	// FailureKindStartFailed means the container did not start.
	FailureKindStartFailed FailureKind = "START_FAILED"
	// FailureKindInspectFailed means the container state could not be read
	// (including "no such container").
	FailureKindInspectFailed FailureKind = "INSPECT_FAILED"
	// FailureKindStopFailed means the container did not stop.
	FailureKindStopFailed FailureKind = "STOP_FAILED"
	// FailureKindRemoveFailed means the container could not be removed.
	FailureKindRemoveFailed FailureKind = "REMOVE_FAILED"
	// FailureKindOOMKilled means the container died of an out-of-memory kill.
	FailureKindOOMKilled FailureKind = "OOM_KILLED"
	// FailureKindTimeout means the caller's context deadline passed.
	FailureKindTimeout FailureKind = "TIMEOUT"
	// FailureKindCancelled means the caller cancelled the operation.
	FailureKindCancelled FailureKind = "CANCELLED"
)

// IsValid reports whether k is one of the frozen kinds. The empty kind is
// invalid: an unclassified failure must be visible as such, never rendered
// as a success-shaped zero value.
func (k FailureKind) IsValid() bool {
	switch k {
	case FailureKindDaemonUnavailable,
		FailureKindImageNotFound,
		FailureKindPullFailed,
		FailureKindDigestMismatch,
		FailureKindPlatformMismatch,
		FailureKindInvalidSpec,
		FailureKindCreateFailed,
		FailureKindStartFailed,
		FailureKindInspectFailed,
		FailureKindStopFailed,
		FailureKindRemoveFailed,
		FailureKindOOMKilled,
		FailureKindTimeout,
		FailureKindCancelled:
		return true
	default:
		return false
	}
}

// Error is the OCI failure taxonomy: exactly one wrapped cause and one frozen
// kind. Rendered messages are bounded, single-line, and redacted — daemon
// payloads and caller text can never leak a credential, a control character,
// or an unbounded string through an oci error.
type Error struct {
	Kind   FailureKind
	Op     string
	Detail string
	Err    error
}

// Error renders a bounded, non-empty, single-line message. An empty message
// would read as success, so the operation name is always present.
func (e *Error) Error() string {
	op := e.Op
	if op == "" {
		op = opBase
	}
	if e.Detail == "" {
		return op
	}
	return op + ": " + e.Detail
}

// Unwrap exposes the single underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// IsNotFound reports whether err means "the object does not exist" — the
// absence signal cleanup paths verify against. It is deliberately narrower
// than KindOf == INSPECT_FAILED: a daemon-side inspect failure and a genuine
// absence share a kind, and only this check tells them apart.
func IsNotFound(err error) bool { return errdefs.IsNotFound(err) }

// KindOf extracts the frozen kind from an oci failure. It returns the empty
// kind when err carries no oci classification — callers must treat that as
// an unclassified (but still failing) infrastructure error, never as success.
func KindOf(err error) FailureKind {
	var ociErr *Error
	if errors.As(err, &ociErr) {
		return ociErr.Kind
	}
	return ""
}

// newError builds one classified failure. The detail is redacted and bounded
// before it is stored.
func newError(kind FailureKind, op, detail string, err error) *Error {
	return &Error{Kind: kind, Op: op, Detail: redact.RedactString(detail), Err: err}
}

// classifyContext maps a context failure to its frozen kind.
func classifyContext(op string, err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(FailureKindTimeout, op, "operation deadline exceeded", err)
	}
	return newError(FailureKindCancelled, op, "operation cancelled", err)
}

// contextOrBackground lets a nil context degrade to Background instead of a
// nil-channel select, matching every other boundary package.
func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
