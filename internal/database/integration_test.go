package database_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// This file is M5 B3's real-Docker gate: the database service runs against a
// real PostgreSQL server on a real daemon. It runs only where a daemon is
// reachable (Linux CI) and skips with a written reason elsewhere; CI runs it
// in the dedicated "OCI integration tests (real Docker)" step and in the
// daemon-backed repeated step, while the unit and race steps skip
// `Integration`.
//
// No published port is possible by construction: the OCI contract has no
// port-publish surface, so "no ports" is structural — the proof here is that
// everything works over the internal bridge alone.
//
// Fixture names are the service's deterministic names (skewdeploy-db-…,
// skewdeploy-db-net-…) derived from the run ids below, which are unique per
// test: every real-Docker package shares one daemon (#50's collision rule).
const (
	itestRunID     = "b200b1ed00d5eed1"
	itestFailRunID = "b200b1ed00d5eed2"

	itestPostgresImage = "docker.io/library/postgres:17"
	itestAlpineImage   = "docker.io/library/alpine:3.23"

	// itestSQLStateDenied is insufficient_privilege: the only outcome that
	// proves a denial was the privilege boundary working.
	itestSQLStateDenied = "42501"
)

// requireDockerRuntime returns a daemon-backed runtime or skips the test.
//
// The skip fires only when no daemon is reachable. A Docker Desktop daemon is
// reachable but its container IPs are not host-addressable, so on such a host
// these tests fail rather than skip; ADR 0013 scopes the real-PostgreSQL
// integration to a Linux daemon with direct container addressing, and Desktop
// is out of that scope by design.
func requireDockerRuntime(t *testing.T) oci.Runtime {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rt, err := oci.NewDockerRuntimeFromEnv(ctx)
	if err != nil {
		t.Skipf("a reachable Docker daemon is required for this integration fixture: %v", err)
	}
	return rt
}

// registerServiceCleanup removes the run's container and network by name at
// test end, on a detached bounded context, even when the test failed midway.
// The container goes first: Docker refuses to remove a network that still has
// a container attached. Errors are ignored — this is a safety net over
// verified Close, not a second assertion.
func registerServiceCleanup(t *testing.T, rt oci.Runtime, names database.ResourceNames) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer cancel()
		_ = rt.Remove(ctx, names.Container)
		if network, err := rt.InspectNetwork(ctx, names.Network); err == nil {
			_ = rt.RemoveNetwork(ctx, network.ID)
		}
	})
}

// countRunEvents counts one event type in a run's retained events.
func countRunEvents(events []domain.RunEvent, typ domain.RunEventType) int {
	n := 0
	for _, e := range events {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// openSQL opens one session through the pgx stdlib driver and pings it. Only
// deliberate DSN reveals reach this; failure messages carry server text,
// never credentials.
func openSQL(t *testing.T, ctx context.Context, role string, dsn database.DSN) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn.Reveal())
	if err != nil {
		t.Fatalf("open the %s session: %v", role, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping the %s session: %v", role, err)
	}
	return db
}

func execSQL(t *testing.T, ctx context.Context, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.ExecContext(ctx, statement); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
}

// assertDenied asserts that an operation failed with SQLSTATE 42501: a denial
// from any other cause (or a success) is not proof of the boundary.
func assertDenied(t *testing.T, err error, statement, name string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: %q succeeded, want SQLSTATE %s", name, statement, itestSQLStateDenied)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("%s: %q failed with a non-SQLSTATE error %T: %v", name, statement, err, err)
	}
	if pgErr.Code != itestSQLStateDenied {
		t.Fatalf("%s: %q SQLSTATE = %s, want %s", name, statement, pgErr.Code, itestSQLStateDenied)
	}
}

// TestDatabaseServiceRealPostgresIntegration is B3's gate: Start runs against
// a real PostgreSQL server, the identity model is verified independently
// through the returned DSNs, and one Manager.Close removes both resources
// with verification.
func TestDatabaseServiceRealPostgresIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	names, err := database.NamesForRun(itestRunID)
	if err != nil {
		t.Fatalf("NamesForRun(%q) = %v, want nil", itestRunID, err)
	}
	registerServiceCleanup(t, rt, names)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	m, err := run.OpenManager(t.TempDir(), run.Options{
		LeaseTTL:      10 * time.Minute,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	if err != nil {
		t.Fatalf("OpenManager = %v, want nil; chain: %s", err, errChain(err))
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer closeCancel()
		_ = m.CloseStore(closeCtx)
	})
	if _, err := m.Create(ctx, itestRunID); err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	if _, err := m.Start(ctx, itestRunID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}

	starter, err := database.NewStarter(rt, m.RecordResource, database.OpenPGX, database.Options{})
	if err != nil {
		t.Fatalf("NewStarter = %v, want nil; chain: %s", err, errChain(err))
	}
	svc, err := starter.Start(ctx, database.StartRequest{
		RunID:    itestRunID,
		Image:    itestPostgresImage,
		Platform: oci.Platform{OS: "linux", Arch: "amd64"},
		Timeout:  4 * time.Minute,
		Memory:   validBudget(),
	})
	if err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	if svc == nil {
		t.Fatal("Start returned a nil service")
	}

	info := svc.Info()
	if info.RunID != itestRunID || info.Database != database.DatabaseName {
		t.Fatalf("info = %+v, want the run and database", info)
	}
	if info.ContainerName != names.Container || info.NetworkName != names.Network {
		t.Fatalf("info names = %q/%q, want %q/%q", info.ContainerName, info.NetworkName, names.Container, names.Network)
	}
	// The resolver pins the pure name@digest form (no tag), per the
	// digest-resolution procedure in the runtime contract.
	if !strings.HasPrefix(info.Image.Reference, "docker.io/library/postgres@sha256:") {
		t.Fatalf("image = %q, want the digest-pinned postgres reference", info.Image.Reference)
	}
	if !strings.HasPrefix(info.Image.Digest, "sha256:") ||
		!strings.Contains(info.Image.Reference, "@"+info.Image.Digest) {
		t.Fatalf("image = %q / digest %q, want reference carrying the resolved digest", info.Image.Reference, info.Image.Digest)
	}
	if info.MemoryLimitBytes != validBudget().ContainerLimitBytes ||
		info.PGDataTmpfsBytes != validBudget().PGDataTmpfsBytes {
		t.Fatalf("info bounds = %d/%d, want the request budget", info.MemoryLimitBytes, info.PGDataTmpfsBytes)
	}
	if err := info.Validate(); err != nil {
		t.Fatalf("info.Validate = %v, want nil", err)
	}

	state, err := rt.Inspect(ctx, names.Container)
	if err != nil {
		t.Fatalf("Inspect(%q) = %v, want nil; chain: %s", names.Container, err, errChain(err))
	}
	if !state.Running || state.NetworkAddress == "" {
		t.Fatalf("state = %+v, want running with an attributable bridge address", state)
	}

	// Independent identity verification through the returned DSNs, against the
	// real server: default privileges must cover objects the migrator creates
	// after Start, the app's denials must come from the privilege boundary,
	// and the maintenance database must stay closed to app_runtime.
	migrator := openSQL(t, ctx, "migrator", svc.DSNs().Migrator)
	app := openSQL(t, ctx, "app", svc.DSNs().AppRuntime)

	const postStartTable = "public.itest_post_start"
	execSQL(t, ctx, migrator, "CREATE TABLE "+postStartTable+" (id integer PRIMARY KEY, note text NOT NULL)")
	execSQL(t, ctx, migrator, "INSERT INTO "+postStartTable+" (id, note) VALUES (1, 'migrator')")

	var count int
	if err := app.QueryRowContext(ctx, "SELECT count(*) FROM "+postStartTable).Scan(&count); err != nil {
		t.Fatalf("app reading the post-start table: %v", err)
	}
	if count != 1 {
		t.Fatalf("post-start rows = %d, want 1 (default privileges must cover post-start objects)", count)
	}
	execSQL(t, ctx, app, "INSERT INTO "+postStartTable+" (id, note) VALUES (2, 'app')")

	for _, statement := range []string{
		"CREATE TABLE public.itest_app_denied (id integer)",
		"CREATE ROLE itest_forbidden_role",
		"DROP TABLE " + postStartTable,
	} {
		_, execErr := app.ExecContext(ctx, statement)
		assertDenied(t, execErr, statement, "app denial")
	}

	// The maintenance database is closed to app_runtime by the service's
	// REVOKE; compose the locked-out DSN from the revealed app DSN.
	appDSN := svc.DSNs().AppRuntime.Reveal()
	maintenanceDSN := strings.Replace(appDSN, "/"+database.DatabaseName+"?", "/postgres?", 1)
	if maintenanceDSN == appDSN {
		t.Fatal("the maintenance-DSN rewrite did not apply")
	}
	maintenance, err := sql.Open("pgx", maintenanceDSN)
	if err != nil {
		t.Fatalf("open the maintenance session: %v", err)
	}
	err = maintenance.PingContext(ctx)
	_ = maintenance.Close()
	assertDenied(t, err, "connect to the postgres maintenance database", "maintenance lockout")

	closed, err := m.Close(ctx, itestRunID, domain.RunOutcomeCompleted, "integration run completed")
	if err != nil {
		t.Fatalf("Close = %v, want nil; chain: %s", err, errChain(err))
	}
	if closed.Terminal == nil || closed.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("closed record = %+v, want a COMPLETED terminal outcome", closed)
	}
	if _, err := rt.Inspect(ctx, names.Container); !oci.IsNotFound(err) {
		t.Fatalf("Inspect(%q) after close = %v, want not-found; chain: %s", names.Container, err, errChain(err))
	}
	if _, err := rt.InspectNetwork(ctx, names.Network); !oci.IsNotFound(err) {
		t.Fatalf("InspectNetwork(%q) after close = %v, want not-found; chain: %s", names.Network, err, errChain(err))
	}
	insp, err := m.Inspect(ctx, itestRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil; chain: %s", err, errChain(err))
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceRemove); got != 2 {
		t.Fatalf("verified-removal events = %d, want 2", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("close-failed events = %d, want 0", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want 1", got)
	}
}

// TestDatabaseServiceFailureLeavesStoppedContainerIntegration proves the
// failure path against a real daemon: a container that never becomes a
// database is classified NOT_READY, left stopped (never removed), and removed
// only through one verified Manager.Close.
func TestDatabaseServiceFailureLeavesStoppedContainerIntegration(t *testing.T) {
	rt := requireDockerRuntime(t)
	names, err := database.NamesForRun(itestFailRunID)
	if err != nil {
		t.Fatalf("NamesForRun(%q) = %v, want nil", itestFailRunID, err)
	}
	registerServiceCleanup(t, rt, names)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	m, err := run.OpenManager(t.TempDir(), run.Options{
		LeaseTTL:      10 * time.Minute,
		CloseVerifier: run.CloseVerifierForRuntime(rt),
	})
	if err != nil {
		t.Fatalf("OpenManager = %v, want nil; chain: %s", err, errChain(err))
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(context.Background()), 30*time.Second)
		defer closeCancel()
		_ = m.CloseStore(closeCtx)
	})
	if _, err := m.Create(ctx, itestFailRunID); err != nil {
		t.Fatalf("Create = %v, want nil; chain: %s", err, errChain(err))
	}
	if _, err := m.Start(ctx, itestFailRunID); err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}

	starter, err := database.NewStarter(rt, m.RecordResource, database.OpenPGX, database.Options{})
	if err != nil {
		t.Fatalf("NewStarter = %v, want nil; chain: %s", err, errChain(err))
	}
	svc, err := starter.Start(ctx, database.StartRequest{
		RunID:    itestFailRunID,
		Image:    itestAlpineImage,
		Platform: oci.Platform{OS: "linux", Arch: "amd64"},
		Timeout:  2 * time.Minute,
		Memory:   validBudget(),
	})
	if err == nil {
		t.Fatal("Start = nil error, want a classified NOT_READY failure")
	}
	if svc != nil {
		t.Fatal("Start returned a service on failure")
	}
	if got := database.KindOf(err); got != database.FailureKindNotReady {
		t.Fatalf("kind = %q, want NOT_READY; chain: %s", got, errChain(err))
	}

	// The container is stopped and still present: the service never removes.
	state, err := rt.Inspect(ctx, names.Container)
	if err != nil {
		t.Fatalf("Inspect(%q) after the failed start = %v, want nil (the service never removes); chain: %s",
			names.Container, err, errChain(err))
	}
	if state.Running {
		t.Fatalf("state = %+v, want stopped (the detached stop ran)", state)
	}

	closed, err := m.Close(ctx, itestFailRunID, domain.RunOutcomeError, "database service failed to start")
	if err != nil {
		t.Fatalf("Close = %v, want nil; chain: %s", err, errChain(err))
	}
	if closed.Terminal == nil || closed.Terminal.Outcome != domain.RunOutcomeError {
		t.Fatalf("closed record = %+v, want an ERROR terminal outcome", closed)
	}
	if _, err := rt.Inspect(ctx, names.Container); !oci.IsNotFound(err) {
		t.Fatalf("Inspect(%q) after close = %v, want not-found; chain: %s", names.Container, err, errChain(err))
	}
	if _, err := rt.InspectNetwork(ctx, names.Network); !oci.IsNotFound(err) {
		t.Fatalf("InspectNetwork(%q) after close = %v, want not-found; chain: %s", names.Network, err, errChain(err))
	}
	insp, err := m.Inspect(ctx, itestFailRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil; chain: %s", err, errChain(err))
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceRemove); got != 2 {
		t.Fatalf("verified-removal events = %d, want 2", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventResourceCloseFailed); got != 0 {
		t.Fatalf("close-failed events = %d, want 0", got)
	}
	if got := countRunEvents(insp.Events, domain.RunEventCloseFinished); got != 1 {
		t.Fatalf("close-finished events = %d, want 1", got)
	}
}
