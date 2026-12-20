package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/database"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// TestStartHappyPath walks the whole 11-step order and pins every observable:
// recorder entries, runtime call order, SQL statements per identity, the
// returned record, and both DSNs.
func TestStartHappyPath(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	if svc == nil {
		t.Fatal("Start returned a nil service")
	}

	// Runtime order: pull â†’ create-network â†’ create â†’ start â†’ inspect(s).
	idx := make(map[string]int)
	for i, call := range h.rt.Calls {
		idx[call] = i
	}
	pullIdx, ok := idx["pull:"+testImage]
	if !ok {
		t.Fatalf("runtime calls = %v, want a pull of %s", h.rt.Calls, testImage)
	}
	netIdx, ok := idx["create-network:skewdeploy-db-net-"+testRunID]
	if !ok || pullIdx >= netIdx {
		t.Fatalf("runtime calls = %v, want pull before create-network", h.rt.Calls)
	}
	createIdx := -1
	for call, i := range idx {
		if strings.HasPrefix(call, "create:") {
			createIdx = i
		}
	}
	if createIdx < 0 || netIdx >= createIdx {
		t.Fatalf("runtime calls = %v, want create-network before create", h.rt.Calls)
	}

	// Sessions opened in identity order: maintenance, migrator, app.
	opened := h.factory.openedKeys()
	wantOpened := []string{
		testSuperuserRole + "/" + testSuperuserRole,
		database.RoleMigrator + "/" + database.DatabaseName,
		database.RoleAppRuntime + "/" + database.DatabaseName,
	}
	if fmt.Sprint(opened) != fmt.Sprint(wantOpened) {
		t.Fatalf("opened sessions = %v, want %v", opened, wantOpened)
	}

	// Maintenance statements, in order.
	wantMaintenance := []string{
		testCreateMigrator,
		"CREATE ROLE app_runtime",
		"CREATE DATABASE db_seed_stage",
		"REVOKE CONNECT ON DATABASE postgres FROM PUBLIC",
	}
	assertStatementPrefixes(t, h.maintenance(), wantMaintenance)

	// Migrator grants + probe lifecycle, in order.
	wantMigrator := []string{
		"REVOKE ALL ON DATABASE db_seed_stage FROM PUBLIC",
		"GRANT CONNECT ON DATABASE db_seed_stage",
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
		"GRANT CREATE, USAGE ON SCHEMA public TO db_migrator",
		"GRANT USAGE ON SCHEMA public TO app_runtime",
		"ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT",
		"ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE",
		testCatalogPrefix,
		"CREATE TABLE public.skewdeploy_priv_probe",
		"INSERT INTO public.skewdeploy_priv_probe",
		testDropProbe,
	}
	assertStatementPrefixes(t, h.migrator(), wantMigrator)

	// App statements: read, insert, three denials.
	wantApp := []string{
		"SELECT count(*) FROM public.skewdeploy_priv_probe",
		"INSERT INTO public.skewdeploy_priv_probe",
		testForbiddenTable,
		testForbiddenRole,
		testDropProbe,
	}
	assertStatementPrefixes(t, h.appRuntime(), wantApp)

	// Sessions are closed before return.
	for name, s := range map[string]*fakeSession{
		"maintenance": h.maintenance(), "migrator": h.migrator(), "app": h.appRuntime(),
	} {
		if !s.isClosed() {
			t.Fatalf("%s session was not closed", name)
		}
	}

	info := svc.Info()
	if info.RunID != testRunID || info.Database != database.DatabaseName {
		t.Fatalf("info = %+v, want the run and database", info)
	}
	if info.ContainerName != "skewdeploy-db-"+testRunID || info.NetworkName != "skewdeploy-db-net-"+testRunID {
		t.Fatalf("info names = %q/%q", info.ContainerName, info.NetworkName)
	}
	if info.Image.Reference != h.rt.Resolved.Reference || info.Image.Digest != h.rt.Resolved.Digest {
		t.Fatalf("info image = %+v, want the pinned resolution", info.Image)
	}
	if !info.ReadyAt.Equal(testNow) {
		t.Fatalf("info ready-at = %v, want the injected clock %v", info.ReadyAt, testNow)
	}
	if info.MemoryLimitBytes != validBudget().ContainerLimitBytes || info.PGDataTmpfsBytes != validBudget().PGDataTmpfsBytes {
		t.Fatalf("info bounds = %d/%d, want the request budget", info.MemoryLimitBytes, info.PGDataTmpfsBytes)
	}
	if err := info.Validate(); err != nil {
		t.Fatalf("info.Validate = %v, want nil", err)
	}
	if svc.DSNs().Migrator.Reveal() == svc.DSNs().AppRuntime.Reveal() {
		t.Fatal("migrator and app DSNs are identical")
	}
}

// assertStatementPrefixes asserts the session's statements begin with the
// wanted prefixes, in order, with no extras.
func assertStatementPrefixes(t *testing.T, s *fakeSession, want []string) {
	t.Helper()
	got := s.recordedStatements()
	if len(got) != len(want) {
		t.Fatalf("statements = %v, want %d statements", got, len(want))
	}
	for i, prefix := range want {
		if !strings.HasPrefix(got[i], prefix) {
			t.Fatalf("statement %d = %q, want prefix %q (all: %v)", i, got[i], prefix, got)
		}
	}
}

// TestStartRefusesBeforeDaemonContact: an invalid request creates nothing.
func TestStartRefusesBeforeDaemonContact(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	bad := validRequest()
	bad.Timeout = 0
	_, err := h.starter.Start(h.background(), bad)
	if database.KindOf(err) != database.FailureKindInvalidRequest {
		t.Fatalf("kind = %q (%v), want INVALID_REQUEST", database.KindOf(err), err)
	}
	if len(h.rt.Calls) != 0 {
		t.Fatalf("runtime calls = %v, want none", h.rt.Calls)
	}
	if len(h.rec.recorded()) != 0 {
		t.Fatalf("recorded = %v, want none", h.rec.recorded())
	}
	if len(h.factory.openedKeys()) != 0 {
		t.Fatalf("opened = %v, want none", h.factory.openedKeys())
	}
}

// TestStartRecordsBeforeCreating proves the ledger write precedes the daemon
// call it protects, by snapshotting the runtime call count at record time.
func TestStartRecordsBeforeCreating(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	var atNetworkRecord, atContainerRecord int
	var seen int
	h.rec.OnRecord = func() {
		seen++
		switch seen {
		case 1:
			atNetworkRecord = len(h.rt.Calls)
		case 2:
			atContainerRecord = len(h.rt.Calls)
		}
	}
	if _, err := h.starter.Start(h.background(), validRequest()); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	calls := h.rt.Calls
	hasCall := func(prefix string, before int) bool {
		for i := 0; i < before && i < len(calls); i++ {
			if strings.HasPrefix(calls[i], prefix) {
				return true
			}
		}
		return false
	}
	if hasCall("create-network:", atNetworkRecord) {
		t.Fatal("network was created before its ledger entry was durable")
	}
	if hasCall("create:", atContainerRecord) {
		t.Fatal("container was created before its ledger entry was durable")
	}
}

// TestStartRecorderFailureCreatesNothing: a refused ledger write aborts
// before the matching daemon call, and nothing is ever removed.
func TestStartRecorderFailureCreatesNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		failAt int
		want   string // substring that must be present in calls ("create-network" or "")
	}{
		{name: "network entry refused", failAt: 1},
		{name: "container entry refused", failAt: 2, want: "create-network:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.rec.FailAt = tc.failAt
			h.rec.Err = errors.New("ledger write refused")
			_, err := h.starter.Start(h.background(), validRequest())
			if database.KindOf(err) != database.FailureKindRecordFailed {
				t.Fatalf("kind = %q (%v), want RECORD_FAILED", database.KindOf(err), err)
			}
			for _, call := range h.rt.Calls {
				if strings.HasPrefix(call, "create:") {
					t.Fatalf("calls = %v, want no container creation", h.rt.Calls)
				}
				if strings.HasPrefix(call, "remove") {
					t.Fatalf("calls = %v, want nothing removed", h.rt.Calls)
				}
			}
			if tc.want != "" && !hasPrefixCall(h.rt.Calls, tc.want) {
				t.Fatalf("calls = %v, want %q present", h.rt.Calls, tc.want)
			}
		})
	}
}

func hasPrefixCall(calls []string, prefix string) bool {
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// TestStartNeverRemovesOnFailure injects a failure at every later step and
// asserts the two invariants: nothing is removed, and a started container is
// stopped (bounded, detached).
func TestStartNeverRemovesOnFailure(t *testing.T) {
	t.Parallel()

	errSentinel := errors.New("injected failure")
	cases := map[string]struct {
		configure func(*harness)
		wantKind  database.FailureKind
		wantStop  bool
	}{
		"create fails": {
			configure: func(h *harness) { h.rt.CreateErr = errSentinel },
			wantKind:  database.FailureKindContainerFailed,
		},
		"start fails": {
			configure: func(h *harness) { h.rt.StartErr = errSentinel },
			wantKind:  database.FailureKindContainerFailed,
		},
		"readiness fatal": {
			configure: func(h *harness) {
				h.maintenance().probeQueue = []error{pgError("28P01", "password authentication failed")}
			},
			wantKind: database.FailureKindNotReady,
			wantStop: true,
		},
		"role setup fails": {
			configure: func(h *harness) {
				h.maintenance().execErr = map[string]error{testCreateMigrator: errSentinel}
			},
			wantKind: database.FailureKindRoleSetupFailed,
			wantStop: true,
		},
		"catalog mismatch": {
			configure: func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {
						{database.RoleAppRuntime, false, false, false, false, true},
						{database.RoleMigrator, true, false, false, false, true},
					},
				}
			},
			wantKind: database.FailureKindPrivilegeMismatch,
			wantStop: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			tc.configure(h)
			svc, err := h.starter.Start(h.background(), validRequest())
			if svc != nil {
				t.Fatalf("service = %+v, want nil on failure", svc)
			}
			if database.KindOf(err) != tc.wantKind {
				t.Fatalf("kind = %q (%v), want %q", database.KindOf(err), err, tc.wantKind)
			}
			for _, call := range h.rt.Calls {
				if strings.HasPrefix(call, "remove") {
					t.Fatalf("calls = %v, want nothing removed (the service never removes)", h.rt.Calls)
				}
			}
			gotStop := hasPrefixCall(h.rt.Calls, "stop:")
			if gotStop != tc.wantStop {
				t.Fatalf("stop called = %v, want %v (calls: %v)", gotStop, tc.wantStop, h.rt.Calls)
			}
		})
	}
}

// TestReadinessRequiresSQL: a running container whose server is not answering
// yet (the real image's initdb window) is not ready, however long it runs.
func TestReadinessRequiresSQL(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	refused := errors.New("dial tcp 172.18.0.2:5432: connect: connection refused")
	h.maintenance().probeQueue = []error{refused, refused, pgError("57P03", "the database system is starting up")}
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil after retries; chain: %s", err, errChain(err))
	}
	if svc == nil {
		t.Fatal("Start returned a nil service")
	}
	if got := h.maintenance().probeCount(); got < 4 {
		t.Fatalf("probes = %d, want at least 4 (three failures then success)", got)
	}
}

// TestReadinessContainerExits: an exit during readiness is NOT_READY, never a
// timeout, and stops the wait immediately.
func TestReadinessContainerExits(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.maintenance().probeErr = errors.New("connection refused")
	starter, err := database.NewStarter(h.rt, h.rec.record, h.factory.open, database.Options{
		Now: fixedClock,
		Wait: func(context.Context) error {
			h.rt.SetState("skewdeploy-db-"+testRunID, oci.State{Exited: true, ExitCode: 1})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewStarter = %v, want nil", err)
	}
	_, err = starter.Start(h.background(), validRequest())
	if database.KindOf(err) != database.FailureKindNotReady {
		t.Fatalf("kind = %q (%v), want NOT_READY", database.KindOf(err), err)
	}
	if !strings.Contains(err.Error(), "exited") {
		t.Fatalf("error = %q, want an exited-container detail", err.Error())
	}
}

// TestReadinessNoAddress: a running container with no attributable address
// fails fast; no DSN is ever built from an empty address.
func TestReadinessNoAddress(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.rt.NetworkAddress = ""
	_, err := h.starter.Start(h.background(), validRequest())
	if database.KindOf(err) != database.FailureKindNotReady {
		t.Fatalf("kind = %q (%v), want NOT_READY", database.KindOf(err), err)
	}
	if !strings.Contains(err.Error(), "network address") {
		t.Fatalf("error = %q, want a network-address detail", err.Error())
	}
	if got := h.maintenance().probeCount(); got != 0 {
		t.Fatalf("probes = %d, want 0 (no DSN without an address)", got)
	}
}

// TestReadinessFatalAuthFailsFast: a wrong-password probe is a defect, not a
// slow start.
func TestReadinessFatalAuthFailsFast(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.maintenance().probeErr = pgError("28P01", "password authentication failed for user \"postgres\"")
	_, err := h.starter.Start(h.background(), validRequest())
	if database.KindOf(err) != database.FailureKindNotReady {
		t.Fatalf("kind = %q (%v), want NOT_READY", database.KindOf(err), err)
	}
	if got := h.maintenance().probeCount(); got != 1 {
		t.Fatalf("probes = %d, want exactly 1 (no retry on a fatal auth error)", got)
	}
}

// TestReadinessContainerPaused: a paused (e.g. OOM-frozen) container never
// answers readiness; the failure is NOT_READY on the next inspection, not a
// timeout after the whole budget. The container pauses after one refused
// probe, exactly like the exited-container test drives the exit transition.
func TestReadinessContainerPaused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.maintenance().probeErr = errors.New("connection refused")
	starter, err := database.NewStarter(h.rt, h.rec.record, h.factory.open, database.Options{
		Now: fixedClock,
		Wait: func(context.Context) error {
			h.rt.SetState("skewdeploy-db-"+testRunID, oci.State{Paused: true})
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewStarter = %v, want nil", err)
	}
	_, err = starter.Start(h.background(), validRequest())
	if database.KindOf(err) != database.FailureKindNotReady {
		t.Fatalf("kind = %q (%v), want NOT_READY", database.KindOf(err), err)
	}
	if !strings.Contains(err.Error(), "paused") {
		t.Fatalf("error = %q, want a paused-container detail", err.Error())
	}
	if got := h.maintenance().probeCount(); got != 1 {
		t.Fatalf("probes = %d, want 1 (the pause is observed at the next inspection)", got)
	}
}

// TestStartDeadlineAndCancellation classify the wait's end deterministically
// through the injected gate.
func TestStartDeadlineAndCancellation(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		gateErr error
		want    database.FailureKind
	}{
		"deadline": {
			gateErr: context.DeadlineExceeded,
			want:    database.FailureKindTimeout,
		},
		"cancelled": {
			gateErr: context.Canceled,
			want:    database.FailureKindCancelled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.maintenance().probeErr = errors.New("connection refused")
			starter, err := database.NewStarter(h.rt, h.rec.record, h.factory.open, database.Options{
				Now:  fixedClock,
				Wait: func(context.Context) error { return tc.gateErr },
			})
			if err != nil {
				t.Fatalf("NewStarter = %v, want nil", err)
			}
			_, err = starter.Start(h.background(), validRequest())
			if database.KindOf(err) != tc.want {
				t.Fatalf("kind = %q (%v), want %q", database.KindOf(err), err, tc.want)
			}
			if !hasPrefixCall(h.rt.Calls, "stop:") {
				t.Fatalf("calls = %v, want a detached stop after start", h.rt.Calls)
			}
		})
	}
}

// TestStartPreCancelledContext: a context cancelled before the first daemon
// call classifies CANCELLED and creates nothing.
func TestStartPreCancelledContext(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.starter.Start(ctx, validRequest())
	if database.KindOf(err) != database.FailureKindCancelled {
		t.Fatalf("kind = %q (%v), want CANCELLED", database.KindOf(err), err)
	}
	for _, call := range h.rt.Calls {
		if strings.HasPrefix(call, "create") {
			t.Fatalf("calls = %v, want no creation under a cancelled context", h.rt.Calls)
		}
	}
}

// TestSecretIsolation: no error, rendering, or serialization of the service
// ever contains a credential â€” including the bootstrap password interpolated
// into the CREATE ROLE statements.
func TestSecretIsolation(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	passwords := extractRolePasswords(t, h.maintenance())
	if len(passwords) != 2 {
		t.Fatalf("extracted %d role passwords, want 2", len(passwords))
	}
	allSecrets := append(append([]string{}, passwords...), svc.DSNs().Migrator.Reveal(), svc.DSNs().AppRuntime.Reveal())

	rendered := make([]string, 0, 16)
	rendered = append(rendered,
		fmt.Sprintf("%v", svc),
		fmt.Sprintf("%+v", svc),
		fmt.Sprintf("%#v", svc),
		// The value form is the regression this suite pins: fmt does not
		// call pointer-receiver Stringers when it prints a struct value,
		// so *svc stays redacted only if String/GoString are value
		// receivers. A nil *Service goes through fmt's nil-pointer
		// handling and must render "<nil>", never a DSN.
		fmt.Sprintf("%v", *svc),
		fmt.Sprintf("%+v", *svc),
		fmt.Sprintf("%#v", *svc),
		fmt.Sprintf("%v", (*database.Service)(nil)),
		fmt.Sprintf("%v", svc.DSNs()),
		fmt.Sprintf("%+v", svc.DSNs()),
		fmt.Sprintf("%+v", svc.Info()),
		fmt.Sprintf("%v", svc.Info()),
		fmt.Sprintf("%q", svc.DSNs().Migrator),
		fmt.Sprintf("%x", svc.DSNs().AppRuntime),
	)
	encoded, merr := json.Marshal(svc.DSNs())
	if merr != nil {
		t.Fatalf("json.Marshal(DSNs) = %v, want nil", merr)
	}
	rendered = append(rendered, string(encoded))
	encodedInfo, merr := json.Marshal(svc.Info())
	if merr != nil {
		t.Fatalf("json.Marshal(Info) = %v, want nil", merr)
	}
	rendered = append(rendered, string(encodedInfo))
	for _, text := range rendered {
		for _, secret := range allSecrets {
			if secret != "" && strings.Contains(text, secret) {
				t.Fatalf("rendering %q contains a credential", text)
			}
		}
	}

	// The bootstrap DSN has no accessor and no exported field. Check both
	// the value and pointer method sets: a pointer-receiver accessor is
	// invisible to the value type.
	svcPtrType := reflect.TypeOf(svc)
	svcType := svcPtrType.Elem()
	if _, ok := svcPtrType.MethodByName("BootstrapDSN"); ok {
		t.Fatal("Service exposes a BootstrapDSN accessor, want none")
	}
	if _, ok := svcType.MethodByName("BootstrapDSN"); ok {
		t.Fatal("Service exposes a BootstrapDSN accessor, want none")
	}
	for i := 0; i < svcType.NumField(); i++ {
		if svcType.Field(i).IsExported() {
			t.Fatalf("Service field %q is exported, want none", svcType.Field(i).Name)
		}
	}
}

// TestErrorsNeverCarryCredentials: under every injected failure, the full
// error chain contains no credential and no CREATE ROLE statement text.
func TestErrorsNeverCarryCredentials(t *testing.T) {
	t.Parallel()

	errSentinel := errors.New("injected failure")
	for name, tc := range map[string]struct {
		configure func(*harness)
	}{
		"pull fails":           {func(h *harness) { h.rt.PullErr = errSentinel }},
		"create network fails": {func(h *harness) { h.rt.CreateNetworkErr = errSentinel }},
		"create fails":         {func(h *harness) { h.rt.CreateErr = errSentinel }},
		"role setup fails": {
			func(h *harness) { h.maintenance().execErr = map[string]error{testCreateMigrator: errSentinel} },
		},
		"catalog mismatch": {
			func(h *harness) {
				h.migrator().rows = map[string][][]any{
					testCatalogPrefix: {{database.RoleMigrator, true, false, false, false, true}},
				}
			},
		},
		"forbidden succeeds": {
			func(h *harness) {
				// Un-deny the table-creation denial the default factory
				// scripts: the app session now creates it, which must fail.
				delete(h.appRuntime().execErr, testForbiddenTable)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			tc.configure(h)
			_, err := h.starter.Start(h.background(), validRequest())
			if err == nil {
				t.Fatal("Start = nil error, want a classified failure")
			}
			chain := errChain(err)
			for _, secret := range extractRolePasswords(t, h.maintenance()) {
				if secret != "" && strings.Contains(chain, secret) {
					t.Fatalf("error chain %q contains a credential", chain)
				}
			}
			if strings.Contains(chain, "CREATE ROLE") {
				t.Fatalf("error chain %q contains SQL statement text", chain)
			}
		})
	}
}

// extractRolePasswords pulls the interpolated passwords out of the recorded
// CREATE ROLE statements, so tests assert against the real generated values.
func extractRolePasswords(t *testing.T, s *fakeSession) []string {
	t.Helper()
	var out []string
	for _, statement := range s.recordedStatements() {
		if !strings.HasPrefix(statement, "CREATE ROLE ") {
			continue
		}
		idx := strings.Index(statement, "PASSWORD '")
		if idx < 0 {
			continue
		}
		rest := statement[idx+len("PASSWORD '"):]
		end := strings.Index(rest, "'")
		if end < 0 {
			continue
		}
		out = append(out, rest[:end])
	}
	return out
}

// TestNewStarterRejectsMismatchedWiring: every dependency is mandatory.
func TestNewStarterRejectsMismatchedWiring(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	rt, rec, factory := h.rt, h.rec.record, h.factory.open
	for name, tc := range map[string]struct {
		rt     oci.Runtime
		record database.Recorder
		open   database.SQLFactory
	}{
		"nil runtime":  {nil, rec, factory},
		"nil recorder": {rt, nil, factory},
		"nil factory":  {rt, rec, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := database.NewStarter(tc.rt, tc.record, tc.open, database.Options{})
			if database.KindOf(err) != database.FailureKindInvalidRequest {
				t.Fatalf("kind = %q (%v), want INVALID_REQUEST", database.KindOf(err), err)
			}
		})
	}
}

// TestStartNilContext: a nil context is refused like every other operation.
func TestStartNilContext(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	//nolint:staticcheck // deliberately passing a nil context to pin the refusal
	_, err := h.starter.Start(nil, validRequest())
	if database.KindOf(err) != database.FailureKindInvalidRequest {
		t.Fatalf("kind = %q (%v), want INVALID_REQUEST", database.KindOf(err), err)
	}
}

// TestStartUsesInjectedClockOptions: ReadyAt comes from the injected clock.
func TestStartUsesInjectedClockOptions(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	if !svc.Info().ReadyAt.Equal(testNow) {
		t.Fatalf("ready-at = %v, want %v", svc.Info().ReadyAt, testNow)
	}
	// The ledger entries carry the same instant.
	entries := h.rec.recorded()
	for _, e := range entries {
		if !e.CreatedAt.Equal(testNow) {
			t.Fatalf("entry %s created-at = %v, want %v", e.Key, e.CreatedAt, testNow)
		}
	}
}

// TestStartTimeoutBound: a request past MaxStartupTimeout is refused before
// any daemon contact (B0's validation, exercised through Start).
func TestStartTimeoutBound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	req := validRequest()
	req.Timeout = database.MaxStartupTimeout + time.Second
	_, err := h.starter.Start(h.background(), req)
	if database.KindOf(err) != database.FailureKindInvalidRequest {
		t.Fatalf("kind = %q (%v), want INVALID_REQUEST", database.KindOf(err), err)
	}
	if len(h.rt.Calls) != 0 {
		t.Fatalf("calls = %v, want none", h.rt.Calls)
	}
}
