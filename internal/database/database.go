// Package database is the trusted per-run PostgreSQL service (ADR 0013): it
// starts one server on a per-run internal bridge, creates the db_migrator and
// app_runtime identities, waits for a real SQL readiness response, and returns
// two tightly scoped in-memory DSNs.
//
// The service never removes a container or a network and never writes a run's
// terminal outcome: recording goes through an injected Recorder, and verified
// removal stays with the run close path (ADR 0005). It returns evidence about
// the service — names, image identity, platform, database, timestamps, bounds —
// and no compatibility verdict of any kind.
package database

import (
	"errors"

	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/redact"
)

// Stable operation names for classified failures.
const (
	opBase       = "database"
	opValidate   = "database validate-request"
	opCredential = "database generate-credential"
	opDSN        = "database build-dsn"
	opStart      = "database start"
	opRecord     = "database record-resource"
	opNetwork    = "database create-network"
	opContainer  = "database create-container"
	opReadiness  = "database readiness"
	opRoles      = "database setup-roles"
	opVerify     = "database verify-privileges"
	opStop       = "database stop-container"
)

// FailureKind is the database service's own failure vocabulary. It is
// deliberately separate from the frozen OCI taxonomy (ADR 0007): a failure
// that came from the runtime boundary carries the OCI kind as an attribute
// instead of re-using or extending that set.
type FailureKind string

const (
	// FailureKindInvalidRequest means the request or memory model was
	// refused before any daemon or SQL contact.
	FailureKindInvalidRequest FailureKind = "INVALID_REQUEST"
	// FailureKindCredentialFailed means credential generation failed.
	FailureKindCredentialFailed FailureKind = "CREDENTIAL_FAILED" //nolint:gosec // G101 false positive: a failure kind, not a credential value
	// FailureKindImageFailed means the image could not be resolved or
	// pulled, or its resolution was malformed.
	FailureKindImageFailed FailureKind = "IMAGE_FAILED"
	// FailureKindRecordFailed means the ledger recorder refused the entry,
	// so no resource was created.
	FailureKindRecordFailed FailureKind = "RECORD_FAILED"
	// FailureKindNetworkFailed means the per-run network could not be
	// created or inspected.
	FailureKindNetworkFailed FailureKind = "NETWORK_FAILED"
	// FailureKindContainerFailed means the container could not be created,
	// started, stopped, or inspected.
	FailureKindContainerFailed FailureKind = "CONTAINER_FAILED"
	// FailureKindNotReady means the server never answered SQL readiness
	// under the caller's deadline.
	FailureKindNotReady FailureKind = "NOT_READY"
	// FailureKindRoleSetupFailed means the identity or database setup SQL
	// failed.
	FailureKindRoleSetupFailed FailureKind = "ROLE_SETUP_FAILED"
	// FailureKindPrivilegeMismatch means the catalog or privilege probes
	// disagreed with the intended identity model.
	FailureKindPrivilegeMismatch FailureKind = "PRIVILEGE_MISMATCH"
	// FailureKindTimeout means the caller's context deadline passed.
	FailureKindTimeout FailureKind = "TIMEOUT"
	// FailureKindCancelled means the caller cancelled the operation.
	FailureKindCancelled FailureKind = "CANCELLED"
	// FailureKindInternal means a failure that fits no narrower kind. It is
	// still a classified failure, never a success.
	FailureKindInternal FailureKind = "INTERNAL"
)

// IsValid reports whether k is one of the service's kinds. The empty kind is
// invalid: an unclassified failure must be visible as such.
func (k FailureKind) IsValid() bool {
	switch k {
	case FailureKindInvalidRequest,
		FailureKindCredentialFailed,
		FailureKindImageFailed,
		FailureKindRecordFailed,
		FailureKindNetworkFailed,
		FailureKindContainerFailed,
		FailureKindNotReady,
		FailureKindRoleSetupFailed,
		FailureKindPrivilegeMismatch,
		FailureKindTimeout,
		FailureKindCancelled,
		FailureKindInternal:
		return true
	default:
		return false
	}
}

// Error is one classified database-service failure. Detail is bounded and
// redacted before it is stored, so daemon payloads, SQL text, and credentials
// can never leak through an error. OCIKind carries the frozen runtime kind
// where the failure came from that boundary.
type Error struct {
	Kind    FailureKind
	OCIKind oci.FailureKind
	Op      string
	Detail  string
	Err     error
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

// KindOf extracts the service kind from a database failure. It returns the
// empty kind when err carries no database classification — callers must treat
// that as an unclassified (but still failing) infrastructure error, never as
// success.
func KindOf(err error) FailureKind {
	var dbErr *Error
	if errors.As(err, &dbErr) {
		return dbErr.Kind
	}
	return ""
}

// newError builds one classified failure. The detail is redacted and bounded
// before it is stored.
func newError(kind FailureKind, op, detail string, err error) *Error {
	return &Error{Kind: kind, Op: op, Detail: redact.RedactString(detail), Err: err}
}
