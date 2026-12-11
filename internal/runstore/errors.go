package runstore

import (
	"context"
	"errors"
	"io/fs"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/redact"
)

// Fixed diagnostic fragments shared by more than one call site.
const (
	detailSymlinkRunDir    = "run directory must not be a symlink"
	detailInspectRunDir    = "failed to inspect run directory"
	detailSymlinkStateFile = "symlinked run state file is unsupported"
)

// Error is the runstore failure taxonomy with exactly one wrapped cause and
// a stable domain classification. Rendered messages never contain the state
// root or any absolute host path: every Detail passes through redact, so
// caller-supplied text can never leak a credential or an unbounded message.
type Error struct {
	Kind   domain.ErrorKind
	Op     string
	Detail string
	Err    error
}

// Error renders a bounded, single-line failure message. The message is never
// empty so a failure cannot be mistaken for success.
func (e *Error) Error() string {
	op := e.Op
	if op == "" {
		op = opStore
	}
	if e.Detail == "" {
		return op
	}
	return op + ": " + e.Detail
}

// Unwrap exposes the single underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// newError builds one classified error. The detail is redacted and bounded
// before it is stored, so no rendered message can carry a secret, a control
// character, or an absolute path supplied by a caller.
func newError(kind domain.ErrorKind, op, detail string, err error) *Error {
	return &Error{Kind: kind, Op: op, Detail: redact.RedactString(detail), Err: err}
}

// hasKind reports whether err is a store error carrying kind.
func hasKind(err error, kind domain.ErrorKind) bool {
	var storeErr *Error
	return errors.As(err, &storeErr) && storeErr.Kind == kind
}

// kindOfRunError preserves the domain classification of a wrapped domain
// error and fails closed to INVALID_RECORD for unknown shapes.
func kindOfRunError(err error) domain.ErrorKind {
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return runErr.Kind
	}
	return domain.ErrorKindInvalidRecord
}

// classifyContext maps a context failure to its stable domain kind.
func classifyContext(op string, err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) {
		return newError(domain.ErrorKindTimeout, op, "operation deadline exceeded", err)
	}
	return newError(domain.ErrorKindCancelled, op, "operation cancelled", err)
}

// classifyFS maps an unexpected filesystem failure to a bounded
// infrastructure error. Absence is classified by the caller, which knows
// whether a missing file means RECORD_NOT_FOUND.
//
// Filesystem failures are STORE_IO_FAILED, never MALFORMED_OUTPUT: a caller
// must be able to tell "this run could not be read" from "this run's durable
// document is damaged", because only the latter is repairable state.
func classifyFS(op string, err error) *Error {
	switch {
	case errors.Is(err, context.Canceled):
		return classifyContext(op, err)
	case errors.Is(err, context.DeadlineExceeded):
		return classifyContext(op, err)
	case errors.Is(err, fs.ErrPermission):
		return newError(domain.ErrorKindStoreIOFailed, op, "permission denied accessing run state", err)
	default:
		return newError(domain.ErrorKindStoreIOFailed, op, "run state access failed", err)
	}
}

// contextOrBackground lets a nil context degrade to Background instead of
// hanging forever on a nil-channel select.
func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
