package run

import (
	"context"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Ledger resource kinds the runtime verifier owns. Keys are "<kind>:<id>":
// the prefix is the kind, the remainder is the runtime identity.
const (
	resourceKindContainer = "container"
	resourceKindVolume    = "volume"
	resourceKindNetwork   = "network"
)

// CloseVerifierForRuntime returns the real `Options.CloseVerifier` backed by
// a container runtime (ADR 0010): for each ledger resource it proves the
// underlying object is gone — inspecting, removing what is present, then
// inspecting again — and returns nil only on proof. It runs outside store
// locks (the Close contract), so daemon latency never blocks the store.
//
// Absence is decided by `oci.IsNotFound`, never by kind alone: an
// INSPECT_FAILED from a down daemon is a failure to verify (the entry stays
// unremoved with the failure recorded), while a not-found inspect is proof.
// Kinds the runtime does not own are refused the same way — an entry this
// verifier cannot prove gone is never silently marked removed.
func CloseVerifierForRuntime(rt oci.Runtime) func(context.Context, domain.LedgerResource) error {
	return func(ctx context.Context, res domain.LedgerResource) error {
		id, err := ledgerResourceID(res)
		if err != nil {
			return err
		}
		switch res.Kind {
		case resourceKindContainer:
			return verifyContainerGone(ctx, rt, id)
		case resourceKindVolume:
			return verifyVolumeGone(ctx, rt, id)
		case resourceKindNetwork:
			return verifyNetworkGone(ctx, rt, id)
		default:
			return &domain.RunError{
				Kind:   domain.ErrorKindInvalidRecord,
				Op:     opRunClose,
				Detail: "runtime verifier does not own this resource kind",
			}
		}
	}
}

// ledgerResourceID splits a "<kind>:<id>" ledger key and requires the prefix
// to agree with the entry's Kind — a mismatched key is corrupt ledger state,
// refused rather than guessed at.
func ledgerResourceID(res domain.LedgerResource) (string, error) {
	prefix, id, found := strings.Cut(res.Key, ":")
	if !found || prefix != res.Kind || id == "" {
		return "", &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunClose,
			Detail: "resource key does not match its kind",
		}
	}
	return id, nil
}

func verifyContainerGone(ctx context.Context, rt oci.Runtime, id string) error {
	_, err := rt.Inspect(ctx, id)
	switch {
	case err == nil:
		// Present: remove, then prove absence below.
	case oci.IsNotFound(err):
		return nil // already gone: verified without touching the daemon further
	default:
		return err // daemon-side failure: unverified, entry stays unremoved
	}
	if err := rt.Remove(ctx, id); err != nil {
		if oci.IsNotFound(err) {
			return nil // raced with another remover: gone either way
		}
		return err
	}
	if _, err := rt.Inspect(ctx, id); err == nil {
		return &domain.RunError{
			Kind:   domain.ErrorKindCommandFailed,
			Op:     opRunClose,
			Detail: "container still present after removal",
		}
	} else if !oci.IsNotFound(err) {
		return err
	}
	return nil
}

func verifyNetworkGone(ctx context.Context, rt oci.Runtime, id string) error {
	_, err := rt.InspectNetwork(ctx, id)
	switch {
	case err == nil:
		// Present: remove, then prove absence below.
	case oci.IsNotFound(err):
		return nil
	default:
		return err
	}
	if err := rt.RemoveNetwork(ctx, id); err != nil {
		if oci.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, err := rt.InspectNetwork(ctx, id); err == nil {
		return &domain.RunError{
			Kind:   domain.ErrorKindCommandFailed,
			Op:     opRunClose,
			Detail: "network still present after removal",
		}
	} else if !oci.IsNotFound(err) {
		return err
	}
	return nil
}

func verifyVolumeGone(ctx context.Context, rt oci.Runtime, id string) error {
	_, err := rt.InspectVolume(ctx, id)
	switch {
	case err == nil:
		// Present: remove, then prove absence below.
	case oci.IsNotFound(err):
		return nil
	default:
		return err
	}
	if err := rt.RemoveVolume(ctx, id); err != nil {
		if oci.IsNotFound(err) {
			return nil
		}
		return err
	}
	if _, err := rt.InspectVolume(ctx, id); err == nil {
		return &domain.RunError{
			Kind:   domain.ErrorKindCommandFailed,
			Op:     opRunClose,
			Detail: "volume still present after removal",
		}
	} else if !oci.IsNotFound(err) {
		return err
	}
	return nil
}
