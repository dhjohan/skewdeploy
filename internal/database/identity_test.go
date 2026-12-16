package database_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/database"
)

// TestProbeReadIsVerifiedNotAssumed: the read side of the privilege probe is
// itself proven, not assumed — a denied read, an empty read, or a broken
// catalog query is a mismatch, never a pass.
func TestProbeReadIsVerifiedNotAssumed(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		configure func(*harness)
		wantKind  database.FailureKind
	}{
		"catalog read denied": {
			configure: func(h *harness) {
				h.migrator().queryErr = map[string]error{
					testCatalogPrefix: pgError("42501", "permission denied for function pg_catalog.pg_roles"),
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"probe read denied": {
			configure: func(h *harness) {
				h.appRuntime().queryErr = map[string]error{
					testProbeCountPrefix: pgError("42501", "permission denied for table skewdeploy_priv_probe"),
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"probe read sees no migrator row": {
			configure: func(h *harness) {
				h.appRuntime().rows = map[string][][]any{
					testProbeCountPrefix: {{int64(0)}},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			tc.configure(h)
			svc, err := h.starter.Start(h.background(), validRequest())
			if svc != nil {
				t.Fatalf("service = %+v, want nil", svc)
			}
			if database.KindOf(err) != tc.wantKind {
				t.Fatalf("kind = %q (%v), want %q", database.KindOf(err), err, tc.wantKind)
			}
		})
	}
}

// Identity-focused failure classifications, driven end-to-end through Start.
// Catalog disagreement is PRIVILEGE_MISMATCH; SQL failures during setup or
// probing are ROLE_SETUP_FAILED; a forbidden operation that succeeds is a
// mismatch, and one denied for the wrong reason is a setup failure.
func TestIdentityVerificationClassifications(t *testing.T) {
	t.Parallel()

	denied := func(code string) error { return pgError(code, "permission denied") }
	errSentinel := errors.New("injected statement failure")

	cases := map[string]struct {
		configure func(*harness)
		wantKind  database.FailureKind
	}{
		"migrator is superuser": {
			configure: func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {
						{database.RoleAppRuntime, false, false, false, false, true},
						{database.RoleMigrator, true, false, false, false, true},
					},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"app cannot log in": {
			configure: func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {
						{database.RoleAppRuntime, false, false, false, false, false},
						{database.RoleMigrator, false, false, false, false, true},
					},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"role row missing": {
			configure: func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {
						{database.RoleMigrator, false, false, false, false, true},
					},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"unexpected extra role": {
			configure: func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {
						{database.RoleAppRuntime, false, false, false, false, true},
						{database.RoleMigrator, false, false, false, false, true},
						{"other_role", false, false, false, false, true},
					},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"app can create tables": {
			configure: func(h *harness) {
				h.appRuntime().execErr = map[string]error{
					testForbiddenRole: denied("42501"),
					testDropProbe:     denied("42501"),
				}
				// CREATE TABLE public.skewdeploy_forbidden is deliberately not denied.
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"app can drop the probe table": {
			configure: func(h *harness) {
				h.appRuntime().execErr = map[string]error{
					testForbiddenTable: denied("42501"),
					testForbiddenRole:  denied("42501"),
				}
				// DROP TABLE is deliberately not denied for the app session.
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"denial with the wrong SQLSTATE": {
			configure: func(h *harness) {
				h.appRuntime().execErr = map[string]error{
					testForbiddenTable: denied("42P01"),
				}
			},
			wantKind: database.FailureKindRoleSetupFailed,
		},
		"app cannot read the probe table": {
			configure: func(h *harness) {
				h.appRuntime().execErr = map[string]error{"INSERT INTO": errSentinel}
				h.appRuntime().rows = map[string][][]any{testProbeCountPrefix: {}}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
		},
		"grant fails": {
			configure: func(h *harness) {
				h.migrator().execErr = map[string]error{"ALTER DEFAULT PRIVILEGES": errSentinel}
			},
			wantKind: database.FailureKindRoleSetupFailed,
		},
		"create database fails": {
			configure: func(h *harness) {
				h.maintenance().execErr = map[string]error{"CREATE DATABASE": errSentinel}
			},
			wantKind: database.FailureKindRoleSetupFailed,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			tc.configure(h)
			svc, err := h.starter.Start(h.background(), validRequest())
			if svc != nil {
				t.Fatalf("service = %+v, want nil (no partial service on a failed start)", svc)
			}
			if database.KindOf(err) != tc.wantKind {
				t.Fatalf("kind = %q (%v), want %q", database.KindOf(err), err, tc.wantKind)
			}
			for _, call := range h.rt.Calls {
				if strings.HasPrefix(call, "remove") {
					t.Fatalf("calls = %v, want nothing removed", h.rt.Calls)
				}
			}
			if !hasPrefixCall(h.rt.Calls, "stop:") {
				t.Fatalf("calls = %v, want a detached stop after start", h.rt.Calls)
			}
		})
	}
}

// TestProbeTableDroppedOnSuccess is pinned by the happy path's statement
// order; this test pins it from the failure side: when verification fails,
// the probe table is never dropped by the service (the container is doomed
// and close destroys it), and no statement after the failing one runs.
func TestProbeTableNotDroppedOnFailure(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.migrator().rows = map[string][][]any{
		testCatalogPrefix: {
			{database.RoleAppRuntime, false, false, false, false, true},
			{database.RoleMigrator, true, false, false, false, true},
		},
	}
	if _, err := h.starter.Start(h.background(), validRequest()); database.KindOf(err) != database.FailureKindPrivilegeMismatch {
		t.Fatalf("kind = %q (%v), want PRIVILEGE_MISMATCH", database.KindOf(err), err)
	}
	for _, statement := range h.migrator().recordedStatements() {
		if strings.HasPrefix(statement, "CREATE TABLE public.skewdeploy_priv_probe") {
			t.Fatalf("probe table was created after a catalog mismatch: %v", h.migrator().recordedStatements())
		}
	}
}
