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
}

// Manager drives run lifecycles against a durable store.
type Manager struct {
	store  *runstore.Store
	now    func() time.Time
	holder string
	ttl    time.Duration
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
	return &Manager{store: store, now: now, holder: holder, ttl: ttl}
}

// Close shuts the store down: new operations are rejected, in-flight work is
// drained within ctx, and only then is the state root released.
func (m *Manager) Close(ctx context.Context) error { return m.store.Close(ctx) }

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

// Finish is the one shutdown path. It records the status-change event while
// the lease is still valid, then writes the terminal record, which is also
// how a started run releases its lease. Appending the event afterward would
// be fenced as stale, which is why the event comes first.
//
// The terminal record is the source of truth for the outcome; the event is its
// audit trail. reason is untrusted text and is redacted and bounded before it
// is persisted.
func (m *Manager) Finish(ctx context.Context, runID string, outcome domain.RunOutcome, reason string) (domain.RunRecord, error) {
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	reason = redact.RedactString(reason)

	var finished domain.RunRecord
	err = m.store.Mutate(ctx, runID, rec.Lease, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		terminal := outcome.Status()
		if err := domain.ValidateRunTransition(current.Status, terminal); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventStatusChanged,
			string(current.Status)+" -> "+string(terminal))); err != nil {
			return err
		}
		now := m.now().UTC()
		current.Status = terminal
		current.Terminal = &domain.TerminalRecord{
			Outcome:    outcome,
			FinishedAt: now,
			Reason:     reason,
		}
		current.Lease = nil
		current.UpdatedAt = now
		if err := tx.WriteRecord(current); err != nil {
			return err
		}
		finished = current
		return nil
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return finished, nil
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
