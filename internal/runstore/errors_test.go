package runstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func TestErrorRenderingIsBoundedAndNeverEmpty(t *testing.T) {
	t.Parallel()

	e := &Error{Kind: domain.ErrorKindStoreLocked, Op: opLock, Detail: "run lock is already held"}
	if e.Error() != opLock+": run lock is already held" {
		t.Fatalf("Error() = %q", e.Error())
	}
	empty := &Error{Kind: domain.ErrorKindStoreLocked}
	if empty.Error() != opStore {
		t.Fatalf("Error() with no op/detail = %q, want %q", empty.Error(), opStore)
	}
	if e.Unwrap() != nil {
		t.Fatalf("Unwrap() = %v, want nil", e.Unwrap())
	}
}

func TestErrorUnwrapExposesSingleCause(t *testing.T) {
	t.Parallel()

	inner := errors.New("disk on fire")
	e := newError(domain.ErrorKindMalformedOutput, opAtomicWrite, "failed to replace durable file", inner)
	if !errors.Is(e, inner) {
		t.Fatalf("errors.Is(e, inner) = false, want true")
	}
	if !errors.Is(e.Unwrap(), inner) {
		t.Fatalf("Unwrap() does not expose the single cause %v", inner)
	}
}

func TestErrorDetailIsRedacted(t *testing.T) {
	t.Parallel()

	// The secret-shaped literal is built by concatenation so the source tree
	// never contains a scannable credential.
	secret := "AIza" + "SyA1234567890abcdefghij1234567890ab"
	e := newError(domain.ErrorKindMalformedOutput, opAtomicWrite, "write failed for token "+secret, nil)
	if strings.Contains(e.Error(), "AIza") {
		t.Fatalf("rendered error leaks the secret-shaped value: %q", e.Error())
	}
	if !strings.Contains(e.Detail, "[REDACTED]") {
		t.Fatalf("Detail = %q, want it to contain [REDACTED]", e.Detail)
	}
	if len(e.Detail) > 512 {
		t.Fatalf("Detail length = %d, want <= 512", len(e.Detail))
	}
}

func TestKindOfRunErrorFailsClosed(t *testing.T) {
	t.Parallel()

	if kind := kindOfRunError(&domain.RunError{Kind: domain.ErrorKindStoreLocked}); kind != domain.ErrorKindStoreLocked {
		t.Fatalf("kindOfRunError(RunError) = %q, want STORE_LOCKED", kind)
	}
	if kind := kindOfRunError(errors.New("plain")); kind != domain.ErrorKindInvalidRecord {
		t.Fatalf("kindOfRunError(plain) = %q, want INVALID_RECORD", kind)
	}
}
