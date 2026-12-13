// Package run owns the M1 run lifecycle on top of the durable store: create,
// start, heartbeat, finish, reclaim, and inspect. It owns no filesystem or
// process code of its own: every durable effect goes through runstore, and
// every lifecycle rule comes from domain.
//
// A Manager is cheap to construct once per command invocation, because nothing
// lifecycle-critical lives in memory. The durable record and the event ledger
// are the state; the manager is the code that moves a run between them.
package run

import (
	"context"
	"errors"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/redact"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// DefaultLeaseTTL is the lease lifetime a Manager acquires and renews. A
// crashed holder stops fencing other writers this long after its last
// heartbeat. Heartbeats here are driven on demand rather than on a timer, so
// the TTL is the recovery latency an operator should expect after a crash.
const DefaultLeaseTTL = 30 * time.Second

// Options configures a Manager.
type Options struct {
	// RepoDir is the target repository the state root must sit outside of.
	// Empty skips the containment check, which is only appropriate in tests.
	RepoDir string
	// HolderID is the lease holder identity. Defaults to DefaultHolderID().
	HolderID string
	// LeaseTTL is the lease lifetime to acquire and renew. Defaults to
	// DefaultLeaseTTL.
	LeaseTTL time.Duration
	// Now is the manager's clock, also handed to the store it opens. Nil means
	// time.Now. Tests inject a fixed or manually advanced clock.
	Now func() time.Time
	// CloseVerifier verifies that one ledger resource has actually been
	// removed before Close marks it removed. Nil treats every resource as
	// verified, which is the M1 seam: M2 installs real resource-specific
	// verifiers. It always runs outside store locks.
	CloseVerifier func(context.Context, domain.LedgerResource) error
}

// Manager drives run lifecycles against a durable store.
type Manager struct {
	store  *runstore.Store
	now    func() time.Time
	holder string
	ttl    time.Duration
	verify func(context.Context, domain.LedgerResource) error
}

// OpenManager opens the durable state root and returns a Manager over it.
func OpenManager(stateRoot string, opts Options) (*Manager, error) {
	store, err := runstore.Open(stateRoot, runstore.Options{RepoDir: opts.RepoDir, Now: opts.Now})
	if err != nil {
		return nil, err
	}
	return NewManager(store, opts), nil
}

// NewManager returns a Manager over an already-open store.
func NewManager(store *runstore.Store, opts Options) *Manager {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	holder := opts.HolderID
	if holder == "" {
		holder = DefaultHolderID()
	}
	ttl := opts.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseTTL
	}
	return &Manager{store: store, now: now, holder: holder, ttl: ttl, verify: opts.CloseVerifier}
}

// Stable operation names for classified manager failures.
const (
	opRunClose  = "run close"
	opRunFinish = "run finish"
)

// CloseStore shuts the store down: new operations are rejected, in-flight work
// is drained within ctx, and only then is the state root released. It does not
// close a run or write a terminal outcome.
func (m *Manager) CloseStore(ctx context.Context) error { return m.store.Close(ctx) }

// contextOrBackground lets a nil context degrade to Background instead of
// panicking on nil-context method calls.
func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Close shuts a run down: it verifies and removes the run's ledger resources
// in reverse dependency order, then records the caller's terminal outcome.
// CloseStore remains the distinct store-shutdown operation.
//
// The request is fully validated before the first write: an unknown outcome, an
// illegal transition, an expired lease, or a malformed or cyclic resource set
// produces no close-started event and invokes no verifier. Resources are then
// swept outside store locks, one durable critical section per resource, so a
// crash or cancellation leaves resumable progress: verified removals are
// durable, and failed ones stay recorded with their error instead of being
// dropped. A resource that cannot be verified is not marked removed, but it
// does not overwrite the caller's terminal outcome either.
//
// reason is untrusted text: it is redacted and bounded before persistence.
func (m *Manager) Close(
	ctx context.Context,
	runID string,
	outcome domain.RunOutcome,
	reason string,
) (domain.RunRecord, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic when Close sweeps resources.
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	if err := validateTerminalRequest(rec, outcome, opRunClose); err != nil {
		return domain.RunRecord{}, err
	}
	if rec.Lease != nil && rec.Lease.Expired(m.now()) {
		return domain.RunRecord{}, &domain.RunError{
			Kind:   domain.ErrorKindLeaseExpired,
			Op:     opRunClose,
			Detail: "lease has expired; reclaim the run before closing it",
		}
	}
	resources, err := m.store.ReadResources(ctx, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	order, err := domain.LedgerCloseOrder(resources)
	if err != nil {
		return domain.RunRecord{}, err
	}
	reason = redact.RedactBound(reason, domain.MaxTerminalReasonLen)

	if err := m.recordCloseStarted(ctx, runID, rec.Lease, outcome); err != nil {
		return domain.RunRecord{}, err
	}
	if err := m.closeResources(ctx, runID, rec.Lease, resources, order); err != nil {
		return domain.RunRecord{}, err
	}
	return m.finalizeClose(ctx, runID, rec.Lease, outcome, reason)
}

// Create brings a run into existence in CREATED and records the creation
// event. An existing run id is RUN_EXISTS, never an overwrite.
func (m *Manager) Create(ctx context.Context, runID string) (domain.RunRecord, error) {
	rec, err := domain.NewRunRecord(runID, m.now().UTC())
	if err != nil {
		return domain.RunRecord{}, err
	}
	if err := m.store.CreateRun(ctx, rec); err != nil {
		return domain.RunRecord{}, err
	}
	if err := m.store.AppendEvent(ctx, rec.RunID, nil,
		m.event(1, domain.RunEventCreated, "run created")); err != nil {
		return domain.RunRecord{}, err
	}
	return rec, nil
}

// Start transitions a run from CREATED to RUNNING. It acquires the lease, then
// writes the RUNNING record and the status-change event in one fenced
// critical section, so no other process can observe a RUNNING record whose
// lease it does not own.
func (m *Manager) Start(ctx context.Context, runID string) (domain.RunRecord, error) {
	lease, err := m.store.AcquireLease(ctx, runID, m.holder, m.ttl)
	if err != nil {
		return domain.RunRecord{}, err
	}
	var started domain.RunRecord
	err = m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
		rec, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := domain.ValidateRunTransition(rec.Status, domain.RunStatusRunning); err != nil {
			return err
		}
		rec.Status = domain.RunStatusRunning
		rec.UpdatedAt = m.now().UTC()
		if err := tx.WriteRecord(rec); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventStatusChanged,
			string(domain.RunStatusCreated)+" -> "+string(domain.RunStatusRunning))); err != nil {
			return err
		}
		started = rec
		return nil
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return started, nil
}

// Heartbeat renews the run's current lease. An unleased run, a run whose
// lease lapsed, or a run reclaimed by another holder is a classified failure,
// never a silent renewal.
func (m *Manager) Heartbeat(ctx context.Context, runID string) error {
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return err
	}
	return m.store.Heartbeat(ctx, runID, rec.Lease, m.ttl)
}

// validateTerminalRequest rejects a terminal request before anything is
// written: an unknown outcome must not fall through RunOutcome.Status as
// ERROR, and the current status must legally transition to the requested
// terminal status. It is shared by Finish and Close so both terminal paths
// enforce the same preflight.
func validateTerminalRequest(current domain.RunRecord, outcome domain.RunOutcome, op string) error {
	if !outcome.IsValid() {
		return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: op, Detail: "unknown run outcome"}
	}
	if err := domain.ValidateRunTransition(current.Status, outcome.Status()); err != nil {
		return err
	}
	return nil
}

// finishLocked persists a validated terminal record inside tx. It owns only
// the terminal record mutation and write; the caller owns reading the current
// record, validating the transition, choosing the event sequence, and appending
// the audit events around this call. reason must already be redacted and
// bounded by the caller.
func (m *Manager) finishLocked(tx *runstore.RunTx, current domain.RunRecord, outcome domain.RunOutcome, reason string) (domain.RunRecord, error) {
	now := m.now().UTC()
	current.Status = outcome.Status()
	current.Terminal = &domain.TerminalRecord{
		Outcome:    outcome,
		FinishedAt: now,
		Reason:     reason,
		Reconciled: false,
	}
	current.Lease = nil
	current.UpdatedAt = now
	if err := tx.WriteRecord(current); err != nil {
		return domain.RunRecord{}, err
	}
	return current, nil
}

// Finish is the terminal-only lifecycle operation. It records the
// status-change event while the lease is still valid, then writes the terminal
// record, which is also how a started run releases its lease. Appending the
// event afterward would be fenced as stale, which is why the event comes first.
//
// The terminal record is the source of truth for the outcome; the event is its
// audit trail. reason is untrusted text and is redacted and bounded before it
// is persisted.
func (m *Manager) Finish(ctx context.Context, runID string, outcome domain.RunOutcome, reason string) (domain.RunRecord, error) {
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	if err := validateTerminalRequest(rec, outcome, opRunFinish); err != nil {
		return domain.RunRecord{}, err
	}
	reason = redact.RedactBound(reason, domain.MaxTerminalReasonLen)

	var finished domain.RunRecord
	err = m.store.Mutate(ctx, runID, rec.Lease, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := validateTerminalRequest(current, outcome, opRunFinish); err != nil {
			return err
		}
		terminal := outcome.Status()
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventStatusChanged,
			string(current.Status)+" -> "+string(terminal))); err != nil {
			return err
		}
		finished, err = m.finishLocked(tx, current, outcome, reason)
		return err
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return finished, nil
}

// recordCloseStarted appends RUN_CLOSE_STARTED in one fenced critical section,
// re-reading and revalidating the record so a status change between Close's
// preflight and this write cannot slip a close into a terminal run.
func (m *Manager) recordCloseStarted(ctx context.Context, runID string, lease *domain.Lease, outcome domain.RunOutcome) error {
	return m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := validateTerminalRequest(current, outcome, opRunClose); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		return tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventCloseStarted, "outcome="+string(outcome)))
	})
}

// closeResources sweeps the precomputed close order outside store locks. Each
// verified removal is its own fenced critical section; each failure is recorded
// durably and the sweep continues with independent siblings. Cancellation
// stops the sweep: already-completed removals stay durable and a later Close
// resumes from them.
func (m *Manager) closeResources(ctx context.Context, runID string, lease *domain.Lease,
	resources []domain.LedgerResource, order []string) error {
	byKey := make(map[string]domain.LedgerResource, len(resources))
	for _, res := range resources {
		byKey[res.Key] = res
	}
	for _, key := range order {
		if err := ctx.Err(); err != nil {
			return classifyContextFailure(opRunClose, err)
		}
		res, ok := byKey[key]
		if !ok {
			return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: "resource key not found in the ledger"}
		}
		if res.RemovedAt != nil {
			// Verified removal is already durable: no verifier call and no
			// duplicate removal event on a resumed close.
			continue
		}

		var verifyErr error
		if m.verify != nil {
			verifyErr = m.verify(ctx, res)
		}
		if verifyErr != nil {
			if err := m.recordCloseFailure(ctx, runID, lease, key, verifyErr); err != nil {
				return err
			}
			continue
		}
		if err := m.store.RemoveResource(ctx, runID, lease, key, m.now().UTC(), true, nil); err != nil {
			return err
		}
	}
	return nil
}

// recordCloseFailure marks one resource's failed verification durably without
// pretending it was removed: the entry keeps RemovedAt nil and
// VerifiedRemoved false, carries a bounded redacted close error, and gets a
// LEDGER_RESOURCE_CLOSE_FAILED event in the same critical section. The event
// records only the validated key and error kind; the redacted message stays on
// the ledger entry.
func (m *Manager) recordCloseFailure(ctx context.Context, runID string, lease *domain.Lease, key string, cause error) error {
	kind := classifyCloseFailure(cause)
	message := redact.RedactBound(cause.Error(), domain.MaxEventDetailLen)
	return m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
		set, err := tx.ReadResources()
		if err != nil {
			return err
		}
		found := false
		for i := range set {
			if set[i].Key != key {
				continue
			}
			if set[i].RemovedAt != nil {
				// A concurrent close already removed it: nothing to record.
				return nil
			}
			set[i].CloseError = &domain.ReportError{Kind: kind, Message: message}
			found = true
			break
		}
		if !found {
			return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: "resource key not found in the ledger"}
		}
		if err := tx.WriteResources(set); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		return tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventResourceCloseFailed, "key="+key+" kind="+string(kind)))
	})
}

// finalizeClose writes the close-finished and status-change events and the
// terminal record in one fenced critical section. The transition is
// revalidated first, so two concurrent closes have exactly one terminal
// winner.
func (m *Manager) finalizeClose(ctx context.Context, runID string, lease *domain.Lease,
	outcome domain.RunOutcome, reason string) (domain.RunRecord, error) {
	var closed domain.RunRecord
	err := m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := validateTerminalRequest(current, outcome, opRunClose); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventCloseFinished, "outcome="+string(outcome))); err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+2, domain.RunEventStatusChanged,
			string(current.Status)+" -> "+string(outcome.Status()))); err != nil {
			return err
		}
		closed, err = m.finishLocked(tx, current, outcome, reason)
		return err
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return closed, nil
}

// classifyContextFailure maps a context failure to a classified run error.
func classifyContextFailure(op string, err error) error {
	kind := domain.ErrorKindCancelled
	detail := "operation cancelled"
	if errors.Is(err, context.DeadlineExceeded) {
		kind = domain.ErrorKindTimeout
		detail = "operation deadline exceeded"
	}
	return &domain.RunError{Kind: kind, Op: op, Detail: detail}
}

// classifyCloseFailure preserves a known classification from the verifier's
// error and otherwise maps context failures and unknown causes.
func classifyCloseFailure(err error) domain.ErrorKind {
	var storeErr *runstore.Error
	if errors.As(err, &storeErr) {
		return storeErr.Kind
	}
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return runErr.Kind
	}
	switch {
	case errors.Is(err, context.Canceled):
		return domain.ErrorKindCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return domain.ErrorKindTimeout
	default:
		return domain.ErrorKindCommandFailed
	}
}

// Reclaim is the resume path after a crash: it installs a new lease
// generation, reclaiming the stale lock directory once the old lease has
// lapsed, and repairs a ledger tail torn by the crash in the same critical
// section. The returned lease is the caller's new fencing token, and the
// report says what the crash cost: how many tail bytes were dropped and which
// sequence number is retained.
func (m *Manager) Reclaim(ctx context.Context, runID string) (*domain.Lease, runstore.LedgerRepair, error) {
	return m.store.ReclaimLease(ctx, runID, m.holder, m.ttl)
}

// LeaseState is the derived ownership view of a run at inspection time.
type LeaseState string

const (
	// LeaseStateNone means the run carries no lease.
	LeaseStateNone LeaseState = "NONE"
	// LeaseStateActive means the run's lease has not expired.
	LeaseStateActive LeaseState = "ACTIVE"
	// LeaseStateExpired means the run's lease has lapsed, which is what a
	// crashed holder looks like and what makes Reclaim meaningful.
	LeaseStateExpired LeaseState = "EXPIRED"
)

// Inspection is the public, path-free view of one run: the domain report, the
// retained events, and the lease state derived from the manager's clock.
type Inspection struct {
	Report     domain.RunReport  `json:"report"`
	Events     []domain.RunEvent `json:"events"`
	LeaseState LeaseState        `json:"leaseState"`
}

// Inspect reads the run's record and retained events and derives its lease
// state. A crashed run is inspectable: reads bypass a stale lock directory
// once the lease has lapsed, and a corrupt ledger still fails closed.
func (m *Manager) Inspect(ctx context.Context, runID string) (Inspection, error) {
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return Inspection{}, err
	}
	events, err := m.store.ReadEvents(ctx, runID)
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{
		Report:     domain.NewRunReport(rec),
		Events:     events,
		LeaseState: leaseStateOf(rec.Lease, m.now()),
	}, nil
}

// leaseStateOf derives the ownership view from the durable lease and the
// manager's clock.
func leaseStateOf(lease *domain.Lease, now time.Time) LeaseState {
	if lease == nil {
		return LeaseStateNone
	}
	if lease.Expired(now) {
		return LeaseStateExpired
	}
	return LeaseStateActive
}

// event builds one audit event with the manager's clock and a redacted,
// bounded detail.
func (m *Manager) event(seq uint64, typ domain.RunEventType, detail string) domain.RunEvent {
	return domain.RunEvent{
		Seq:      seq,
		TS:       m.now().UTC(),
		Type:     typ,
		Detail:   redact.RedactString(detail),
		Redacted: true,
	}
}
