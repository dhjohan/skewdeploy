package run

import (
	"errors"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// IsLeaseLoss reports whether err is proof that the run's lease was lost
// while a heartbeat loop was running. It is the gate a caller applies to
// Manager.Run's classified exit before forwarding it to
// execution.Options.LeaseLost: only an expired lease or a lease reclaimed
// by another holder proves ownership loss.
//
// Every other exit — caller cancellation, deadline, store shutdown, a
// terminal run, a preflight lease-not-owned refusal, or an unclassified
// failure — is not lease loss. Forwarding those would let an ordinary
// caller cancellation outrank CANCELLED as HEARTBEAT_LOST in execution
// evidence, which outranks every other outcome.
//
// The decision reads the durable classification only; message text is
// never inspected, so a daemon or filesystem message that merely says
// "lease" cannot be mistaken for ownership loss.
func IsLeaseLoss(err error) bool {
	if err == nil {
		return false
	}
	var storeErr *runstore.Error
	if errors.As(err, &storeErr) {
		return isLeaseLossKind(storeErr.Kind)
	}
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return isLeaseLossKind(runErr.Kind)
	}
	return false
}

// isLeaseLossKind is the complete accepted set. LEASE_NOT_OWNED is
// deliberately absent: it is a preflight refusal to start a heartbeat
// loop, not proof that ownership was lost during supervised execution.
func isLeaseLossKind(kind domain.ErrorKind) bool {
	return kind == domain.ErrorKindLeaseExpired || kind == domain.ErrorKindStaleLease
}
