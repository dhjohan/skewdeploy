package oci

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
)

// frozenKinds is the hand-maintained mirror of the FailureKind const block.
// The count is the freeze: adding a kind is a compatibility change and
// requires an ADR (ADR 0007), and this test must be updated deliberately.
var frozenKinds = []FailureKind{
	FailureKindDaemonUnavailable,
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
	FailureKindCancelled,
}

func TestFailureKindSetIsFrozen(t *testing.T) {
	t.Parallel()
	if len(frozenKinds) != 14 {
		t.Fatalf("frozen kind count = %d, want 14 (changing the set requires an ADR)", len(frozenKinds))
	}
	seen := map[FailureKind]bool{}
	for _, kind := range frozenKinds {
		if !kind.IsValid() {
			t.Fatalf("kind %q is in the frozen list but IsValid reports false", kind)
		}
		if seen[kind] {
			t.Fatalf("kind %q appears twice in the frozen list", kind)
		}
		seen[kind] = true
	}
	for _, bogus := range []FailureKind{"", "BOGUS", "daemon_unavailable", "PASS"} {
		if bogus.IsValid() {
			t.Fatalf("kind %q IsValid = true, want false (the set is closed)", bogus)
		}
	}
}

// TestErrorRenderingIsBoundedSingleLineAndRedacted: a detail carrying a
// credential, control characters, and 5000 filler bytes must render as one
// bounded line with the secret scanned out — a failure must never look like
// success or leak its payload.
func TestErrorRenderingIsBoundedSingleLineAndRedacted(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	err := newError(FailureKindPullFailed, opPull, "registry token=hunter2\n"+strings.Repeat("y", 5000), cause)

	rendered := err.Error()
	if rendered == "" {
		t.Fatal("rendered error is empty; it would read as success")
	}
	if strings.Contains(rendered, "\n") {
		t.Fatalf("rendered error is multi-line: %q", rendered)
	}
	if strings.Contains(rendered, "hunter2") {
		t.Fatalf("rendered error leaked the credential: %q", rendered)
	}
	if len(rendered) > 512 {
		t.Fatalf("rendered error = %d bytes, want at most 512", len(rendered))
	}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is does not reach the wrapped cause")
	}
	if got := KindOf(err); got != FailureKindPullFailed {
		t.Fatalf("KindOf = %q, want PULL_FAILED", got)
	}
	if got := KindOf(errors.New("foreign")); got != "" {
		t.Fatalf("KindOf(foreign) = %q, want empty (unclassified)", got)
	}
}

// TestErrorDefaultOp: an error with no op renders the base operation name, so
// the message is never empty.
func TestErrorDefaultOp(t *testing.T) {
	t.Parallel()
	if got := (&Error{Kind: FailureKindDaemonUnavailable}).Error(); got != opBase {
		t.Fatalf("Error() = %q, want %q", got, opBase)
	}
}

// TestIsNotFoundDistinguishesAbsence: only a wrapped not-found cause counts;
// other errors and nil do not — cleanup paths decide "gone" on this alone.
func TestIsNotFoundDistinguishesAbsence(t *testing.T) {
	t.Parallel()
	wrapped := newError(FailureKindInspectFailed, opInspect, "no such container", errdefs.ErrNotFound)
	if !IsNotFound(wrapped) {
		t.Fatal("IsNotFound(wrapped ErrNotFound) = false, want true")
	}
	if IsNotFound(errors.New("daemon unreachable")) {
		t.Fatal("IsNotFound(plain error) = true, want false")
	}
	if IsNotFound(nil) {
		t.Fatal("IsNotFound(nil) = true, want false")
	}
}

// TestClassifyContext pins the context mapping: deadline → TIMEOUT, cancel →
// CANCELLED, both labelled with the caller's operation.
func TestClassifyContext(t *testing.T) {
	t.Parallel()
	if got := classifyContext(opInspect, context.DeadlineExceeded); got.Kind != FailureKindTimeout || got.Op != opInspect {
		t.Fatalf("deadline classified as %+v, want TIMEOUT at %s", got, opInspect)
	}
	if got := classifyContext(opInspect, context.Canceled); got.Kind != FailureKindCancelled {
		t.Fatalf("cancel classified as %q, want CANCELLED", got.Kind)
	}
}

// TestClassifyContextHelpersViaRuntime is covered by the fake tests; here the
// born-expired deadline proves no sleeping is needed to hit TIMEOUT.
func TestBornExpiredContextTimesOut(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	defer cancel()
	f := NewFakeRuntime()
	_, err := f.Inspect(ctx, "anything")
	if KindOf(err) != FailureKindTimeout {
		t.Fatalf("Inspect with a born-expired ctx kind = %q (%v), want TIMEOUT", KindOf(err), err)
	}
}
