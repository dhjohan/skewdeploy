package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
)

// Start bounds. pollInterval is the fixed rhythm between inspections (the
// executor's rhythm); probeAttemptTimeout bounds one readiness attempt so a
// single hung connect cannot eat the whole startup budget. Both are internal
// constants, not options: the injected PollGate is the test seam.
const (
	pollInterval        = 100 * time.Millisecond
	probeAttemptTimeout = 5 * time.Second

	// stopGrace is the grace period handed to the runtime when a failed
	// startup must not leave a server running until close.
	stopGrace = 5 * time.Second
	// stopSlack bounds the detached stop context; cleanup must always be
	// able to run after the caller's context has ended.
	stopSlack = 5 * time.Second
)

// Recorder records one ledger resource before it exists. It is the
// Manager.RecordResource seam: production wiring passes that method, tests
// pass a recording fake. A Recorder failure aborts startup before any
// further daemon contact.
type Recorder func(ctx context.Context, runID string, res domain.LedgerResource) error

// PollGate waits between container inspections. It blocks until the next
// inspection is due and returns the context's error when the caller ends the
// wait. Nil installs the real ticker at pollInterval. Tests inject a gate
// that drives state transitions deterministically — no test sleeps.
type PollGate func(ctx context.Context) error

// Options configures a Starter. Nil fields install production defaults.
type Options struct {
	// Now is the starter's clock, used for ledger entry times and the
	// service's readiness instant. Nil means time.Now.
	Now func() time.Time
	// Wait is the poll gate. Nil means a real timer at pollInterval.
	Wait PollGate
}

// Starter composes the per-run database service over a container runtime, a
// ledger recorder, and a SQL factory. It is stateless and reusable across
// runs; all per-run state lives in the returned Service.
type Starter struct {
	rt     oci.Runtime
	record Recorder
	open   SQLFactory
	now    func() time.Time
	wait   PollGate
}

// NewStarter returns a Starter over rt, record, and open. All three are
// mandatory: there is no startup path that skips the ledger, records nothing,
// or reaches SQL without a session factory, because a service whose server
// is unrecorded or unreachable is exactly the leak ADR 0005 exists to
// prevent.
func NewStarter(rt oci.Runtime, record Recorder, open SQLFactory, opts Options) (*Starter, error) {
	if rt == nil {
		return nil, newError(FailureKindInvalidRequest, opStart, "a container runtime is required", nil)
	}
	if record == nil {
		return nil, newError(FailureKindInvalidRequest, opStart, "a ledger recorder is required", nil)
	}
	if open == nil {
		return nil, newError(FailureKindInvalidRequest, opStart, "a SQL session factory is required", nil)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	wait := opts.Wait
	if wait == nil {
		wait = func(ctx context.Context) error {
			timer := time.NewTimer(pollInterval)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return &Starter{rt: rt, record: record, open: open, now: now, wait: wait}, nil
}

// DSNs is the pair of exposed in-memory connection strings. The bootstrap
// superuser DSN has no accessor.
type DSNs struct {
	// Migrator owns DDL in the run database.
	Migrator DSN
	// AppRuntime is the DML-only identity for application workloads.
	AppRuntime DSN
}

// Service is one started per-run database: its non-secret public record plus
// the two exposed DSNs. It holds no runtime handle and performs no removal.
type Service struct {
	info      ServiceInfo
	dsns      DSNs
	bootstrap DSN
}

// Info returns the service's non-secret record.
func (s *Service) Info() ServiceInfo { return s.info }

// DSNs returns the exposed migrator and application connection strings.
func (s *Service) DSNs() DSNs { return s.dsns }

// String renders only non-secret identity. fmt cannot call DSN.String() on
// unexported fields reached by reflection, so without this renderer printing
// a Service would print the raw connection strings. The receiver is a value,
// not a pointer: fmt does not call pointer-receiver Stringers when it prints
// a struct value, so a *Service-only renderer would leave
// fmt.Sprintf("%v", *svc) leaking the raw DSNs. A nil *Service is rendered
// by fmt's own nil-pointer handling ("<nil>") before any method dispatch,
// so no nil check is needed. The renderer is pinned by the secret-isolation
// test for both value and pointer forms.
func (s Service) String() string {
	return fmt.Sprintf("database service %s in %s", s.info.ContainerName, s.info.Database)
}

// GoString renders the same redacted summary: %#v must never reach a DSN.
func (s Service) GoString() string { return s.String() }

// credentials bundles the three generated secrets of one start. Exactly two
// ever leave the package; the bootstrap never does.
type credentials struct {
	bootstrap Credential
	migrator  Credential
	app       Credential
}

// Start boots one per-run PostgreSQL service in ADR 0013's order: validate,
// generate credentials, pull the pinned image, record both resources before
// creating them, create and start the container, wait for a real SQL
// readiness response, set up and verify the identities, and return non-secret
// evidence plus the two DSNs.
//
// The service never removes anything: a failure after the container started
// stops it with a bounded detached context and leaves verified removal to
// the run close path. A failed Start returns no partial service.
func (s *Starter) Start(ctx context.Context, req StartRequest) (*Service, error) {
	if ctx == nil {
		return nil, newError(FailureKindInvalidRequest, opValidate, "context is required", nil)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	runID, err := domain.NormalizeRunID(req.RunID)
	if err != nil {
		return nil, newError(FailureKindInvalidRequest, opValidate, "run id is invalid", err)
	}
	names, err := req.Names()
	if err != nil {
		return nil, err
	}

	creds, err := newCredentials()
	if err != nil {
		return nil, err
	}

	// The timeout starts at the pull: a slow registry eats the startup budget.
	opCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	var containerID string
	started := false
	// fail is the single exit for a failed start: it classifies the cause
	// under the operation context and stops a started container with a
	// detached bound, joining any stop failure without changing the kind.
	fail := func(err error) (*Service, error) {
		e := contextualize(opCtx, err)
		if started {
			if stopErr := s.stopDetached(opCtx, containerID); stopErr != nil {
				e.Err = errors.Join(e.Err, stopErr)
			}
		}
		return nil, e
	}

	resolved, err := s.rt.Pull(opCtx, req.Image, req.Platform)
	if err != nil {
		return fail(contextFailure(opCtx, err, FailureKindImageFailed, opStart, "resolving and pulling the image failed"))
	}
	if err := resolved.Validate(); err != nil {
		return fail(newError(FailureKindImageFailed, opStart, "pulled image resolution is malformed", err))
	}

	networkEntry, containerEntry := ledgerEntries(names, s.now())
	for _, entry := range []domain.LedgerResource{networkEntry, containerEntry} {
		if err := domain.ValidateNewLedgerResource(entry); err != nil {
			return fail(newError(FailureKindRecordFailed, opRecord, "ledger entry is malformed", err))
		}
	}

	// Record-before-create (ADR 0005): the network entry is durable before
	// the network exists, and the container entry (depending on it) before
	// the container is created.
	if err := s.record(opCtx, runID, networkEntry); err != nil {
		return fail(contextFailure(opCtx, err, FailureKindRecordFailed, opRecord, "recording the network failed"))
	}
	if _, err := s.rt.CreateNetwork(opCtx, names.Network, oci.NetworkOptions{
		Internal: true,
		Labels:   labelsFor(runID),
	}); err != nil {
		return fail(ociFailure(opCtx, FailureKindNetworkFailed, opNetwork, "creating the per-run network failed", err))
	}
	if err := s.record(opCtx, runID, containerEntry); err != nil {
		return fail(contextFailure(opCtx, err, FailureKindRecordFailed, opRecord, "recording the container failed"))
	}

	spec := containerSpecFor(req, names, runID, resolved, creds.bootstrap)
	if err := validEnvShape(spec.Env); err != nil {
		return fail(err)
	}
	created, err := s.rt.Create(opCtx, spec)
	if err != nil {
		return fail(ociFailure(opCtx, FailureKindContainerFailed, opContainer, "creating the database container failed", err))
	}
	containerID = created.ID
	if containerID == "" {
		return fail(newError(FailureKindContainerFailed, opContainer, "runtime returned a container without an id", nil))
	}
	if err := s.rt.Start(opCtx, containerID); err != nil {
		return fail(ociFailure(opCtx, FailureKindContainerFailed, opContainer, "starting the database container failed", err))
	}
	started = true

	maintenance, host, err := s.waitReady(opCtx, containerID, creds.bootstrap)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = maintenance.Close() }()

	if err := s.setupIdentities(opCtx, maintenance, host, creds); err != nil {
		return fail(err)
	}

	readyAt := s.now().UTC()
	info := ServiceInfo{
		SchemaVersion:    ServiceSchemaVersion,
		RunID:            runID,
		ContainerName:    names.Container,
		NetworkName:      names.Network,
		Image:            resolved,
		Database:         DatabaseName,
		ReadyAt:          readyAt,
		MemoryLimitBytes: req.Memory.ContainerLimitBytes,
		PGDataTmpfsBytes: req.Memory.PGDataTmpfsBytes,
	}
	if err := info.Validate(); err != nil {
		return fail(err)
	}

	migratorDSN, err := BuildDSN(RoleMigrator, creds.migrator, host, DatabaseName)
	if err != nil {
		return fail(err)
	}
	appDSN, err := BuildDSN(RoleAppRuntime, creds.app, host, DatabaseName)
	if err != nil {
		return fail(err)
	}
	bootstrapDSN, err := composeDSN(superuserRole, creds.bootstrap, host, maintenanceDatabase)
	if err != nil {
		return fail(err)
	}
	return &Service{
		info:      info,
		dsns:      DSNs{Migrator: migratorDSN, AppRuntime: appDSN},
		bootstrap: bootstrapDSN,
	}, nil
}

// newCredentials generates all three secrets of one start.
func newCredentials() (credentials, error) {
	var out credentials
	var err error
	if out.bootstrap, err = GenerateCredential(); err != nil {
		return credentials{}, err
	}
	if out.migrator, err = GenerateCredential(); err != nil {
		return credentials{}, err
	}
	if out.app, err = GenerateCredential(); err != nil {
		return credentials{}, err
	}
	return out, nil
}

// setupIdentities creates the roles and database over the maintenance
// session, then grants and verifies through short-lived role sessions, each
// closed before returning.
func (s *Starter) setupIdentities(ctx context.Context, maintenance Session, host string, creds credentials) error {
	if err := bootstrapIdentities(ctx, maintenance, creds.migrator, creds.app); err != nil {
		return err
	}

	migratorDSN, err := BuildDSN(RoleMigrator, creds.migrator, host, DatabaseName)
	if err != nil {
		return err
	}
	migrator, err := s.openSession(ctx, migratorDSN, "opening the migrator session failed")
	if err != nil {
		return err
	}
	defer func() { _ = migrator.Close() }()
	if err := migrator.Probe(ctx); err != nil {
		return roleSetupErr("proving the migrator connection failed", err)
	}
	if err := grantPrivileges(ctx, migrator); err != nil {
		return err
	}
	if err := verifyCatalog(ctx, migrator); err != nil {
		return err
	}

	appDSN, err := BuildDSN(RoleAppRuntime, creds.app, host, DatabaseName)
	if err != nil {
		return err
	}
	appSession, err := s.openSession(ctx, appDSN, "opening the application session failed")
	if err != nil {
		return err
	}
	defer func() { _ = appSession.Close() }()

	return verifyPrivilegeProbe(ctx, migrator, appSession)
}

// openSession opens one session, refusing a nil session outright: a factory
// that returns (nil, nil) is a wiring bug, and a nil session would panic
// downstream instead of failing classified.
func (s *Starter) openSession(ctx context.Context, dsn DSN, detail string) (Session, error) {
	session, err := s.open(ctx, dsn)
	if err != nil {
		return nil, roleSetupErr(detail, err)
	}
	if session == nil {
		return nil, newError(FailureKindInternal, opRoles, "SQL session factory returned no session", nil)
	}
	return session, nil
}

// waitReady polls until the container is running **and** a SQL `SELECT 1`
// succeeds, or a classified failure ends the wait. It returns the open
// maintenance session (caller closes) and the container's bridge address.
func (s *Starter) waitReady(ctx context.Context, id string, bootstrap Credential) (Session, string, error) {
	var session Session
	closeSession := func() {
		if session != nil {
			_ = session.Close()
			session = nil
		}
	}
	for {
		state, err := s.rt.Inspect(ctx, id)
		if err != nil {
			closeSession()
			return nil, "", ociFailure(ctx, FailureKindContainerFailed, opReadiness, "inspecting the container failed", err)
		}
		if state.Exited {
			closeSession()
			cause := fmt.Errorf("container exited with code %d before answering SQL readiness", state.ExitCode)
			return nil, "", newError(FailureKindNotReady, opReadiness, "container exited before SQL readiness", cause)
		}
		if state.Paused {
			closeSession()
			return nil, "", newError(FailureKindNotReady, opReadiness, "container is paused and will not answer readiness", nil)
		}
		if state.Running && state.NetworkAddress == "" {
			// The address is assigned at attachment; a running container
			// without one violates the spec we created, so waiting cannot
			// heal it.
			closeSession()
			return nil, "", newError(FailureKindNotReady, opReadiness, "container has no attributable network address", nil)
		}
		if state.Running && state.NetworkAddress != "" {
			if session == nil {
				dsn, derr := composeDSN(superuserRole, bootstrap, state.NetworkAddress, maintenanceDatabase)
				if derr != nil {
					return nil, "", newError(FailureKindNotReady, opReadiness, "readiness session could not be composed", derr)
				}
				sess, ferr := s.open(ctx, dsn)
				if ferr != nil {
					return nil, "", newError(FailureKindNotReady, opReadiness, "opening the readiness session failed", ferr)
				}
				if sess == nil {
					return nil, "", newError(FailureKindInternal, opReadiness, "SQL session factory returned no session", nil)
				}
				session = sess
			}
			host := state.NetworkAddress
			probeCtx, probeCancel := context.WithTimeout(ctx, probeAttemptTimeout)
			perr := session.Probe(probeCtx)
			probeCancel()
			if perr == nil {
				return session, host, nil
			}
			if sqlStateFatalProbe(sqlState(perr)) {
				closeSession()
				return nil, "", newError(FailureKindNotReady, opReadiness, "readiness probe failed fatally", perr)
			}
			// Transport-level failure (refused, still starting up): keep
			// polling until the deadline classifies the wait.
		}
		if werr := s.wait(ctx); werr != nil {
			closeSession()
			return nil, "", contextFailure(ctx, werr, FailureKindNotReady, opReadiness, "readiness wait failed")
		}
	}
}

// stopDetached stops a started container on a detached bounded context: the
// caller's context has already ended on the timeout/cancel paths, and
// stopping on it would be a no-op. It never removes.
func (s *Starter) stopDetached(ctx context.Context, id string) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace+stopSlack)
	defer cancel()
	if err := s.rt.Stop(stopCtx, id, stopGrace); err != nil {
		return newError(FailureKindContainerFailed, opStop, "stopping the database container failed", err)
	}
	return nil
}

// ociFailure builds one classified failure from a runtime-boundary cause,
// carrying the frozen OCI kind as an attribute. A context failure supersedes
// the step kind: the deadline, not the operation, is what ended the wait.
func ociFailure(ctx context.Context, kind FailureKind, op, detail string, cause error) *Error {
	if e := contextErr(ctx, cause, op); e != nil {
		return e
	}
	e := newError(kind, op, detail, cause)
	e.OCIKind = oci.KindOf(cause)
	return e
}

// contextFailure classifies a step failure, preferring TIMEOUT/CANCELLED
// when the operation context (or the wait's own error) says the wait ended
// rather than the operation failing.
func contextFailure(ctx context.Context, waitErr error, kind FailureKind, op, detail string) *Error {
	if e := contextErr(ctx, waitErr, op); e != nil {
		return e
	}
	return newError(kind, op, detail, waitErr)
}

func contextErr(ctx context.Context, cause error, op string) *Error {
	switch {
	case errors.Is(cause, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return newError(FailureKindTimeout, op, "startup deadline exceeded", cause)
	case errors.Is(cause, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
		return newError(FailureKindCancelled, op, "startup cancelled", cause)
	default:
		return nil
	}
}

// contextualize reclassifies an identity-setup failure under the operation's
// context: a deadline or cancellation during setup is reported as such, not
// as a role failure. Non-context failures pass through unchanged, keeping
// their operation and kind.
func contextualize(ctx context.Context, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		if ce := contextErr(ctx, e.Err, e.Op); ce != nil {
			return ce
		}
		return e
	}
	return newError(FailureKindInternal, opRoles, "identity setup failed", err)
}
