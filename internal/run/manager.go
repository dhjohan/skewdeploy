// Package run owns the M1 run lifecycle on top of the durable store: create,
// start, heartbeat, run, finish, reclaim, reconcile, and inspect. It owns no
// filesystem or process code of its own: every durable effect goes through
// runstore, and every lifecycle rule comes from domain.
//
// Heartbeat is the single renewal; Run is the loop that keeps a live run's
// lease renewed while the caller does its work. A Manager is cheap to construct
// once per command invocation, because nothing lifecycle-critical lives in
// memory. The durable record and the event ledger are the state; the manager is
// the code that moves a run between them.
package run

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/redact"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// DefaultLeaseTTL is the lease lifetime a Manager acquires and renews. A
// crashed holder stops fencing other writers this long after its last
// heartbeat. Heartbeat renews on demand and Run renews on a timer, so the TTL
// is also the recovery latency an operator should expect after a crash.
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
	// HeartbeatInterval is the lease renewal rhythm Run uses. Zero means a
	// third of LeaseTTL, which keeps each renewal well inside the slot the
	// lease grants. A non-zero interval must be below LeaseTTL: an interval at
	// or beyond the TTL lets the lease lapse before the next renewal, so it is
	// a misconfiguration rather than a slow loop.
	HeartbeatInterval time.Duration
	// HeartbeatGate bounds Run's wait between renewals. It blocks until the
	// next renewal is due and returns the context's error when the caller
	// ends the wait. Nil means the real clock, which waits one
	// HeartbeatInterval on a ticker.
	//
	// It is a seam rather than a hook: tests replace it with a handshake that
	// reports "the loop is parked, nothing in flight" and then lets a renewal
	// through on demand, so a test drives exactly the renewal it means to
	// assert without ever sleeping or racing an in-flight write.
	HeartbeatGate func(ctx context.Context) error
}

// Manager drives run lifecycles against a durable store.
type Manager struct {
	store    *runstore.Store
	now      func() time.Time
	holder   string
	ttl      time.Duration
	interval time.Duration
	verify   func(context.Context, domain.LedgerResource) error
	gate     func(context.Context) error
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
	interval := opts.HeartbeatInterval
	if interval < 0 {
		interval = 0
	}
	return &Manager{
		store:    store,
		now:      now,
		holder:   holder,
		ttl:      ttl,
		interval: interval,
		verify:   opts.CloseVerifier,
		gate:     opts.HeartbeatGate,
	}
}

// Stable operation names and diagnostics for classified manager failures.
const (
	opRunClose               = "run close"
	opRunFinish              = "run finish"
	opRunHeartbeat           = "run heartbeat"
	opRunReconcile           = "run reconcile"
	opRunList                = "run list"
	opRunRecordResource      = "run record-resource"
	detailResourceSetChanged = "resource set changed during close"
	detailContextRequired    = "context is required"
)

// closeMutation is the one final state Close allows a ledger entry it swept to
// be in. It is the postcondition the final transaction enforces, not a marker
// that an entry was touched: a sweep that called RemoveResource must leave the
// entry verified-removed with no close error, and a sweep that recorded a
// verification failure must leave the entry unremoved carrying exactly the
// error it recorded. Anything else — an outside edit to a swept entry under
// the same lease, a removal that appeared without this sweep's verification —
// is a resource-set change and is rejected before the terminal write.
type closeMutation struct {
	// removed reports that this sweep produced a verified removal.
	removed bool
	// closeError is the exact bounded error this sweep recorded for an entry
	// whose verification failed. Nil for a removal.
	closeError *domain.ReportError
}

// CloseStore shuts the store down: new operations are rejected, in-flight work
// is drained within ctx, and only then is the state root released. It does not
// close a run or write a terminal outcome.
func (m *Manager) CloseStore(ctx context.Context) error { return m.store.Close(ctx) }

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
// dropped.
//
// Close terminalizes only when every resource was verified removed. If any
// resource could not be verified, no terminal record is written: the run stays
// RUNNING and Close returns a classified error naming the unverified keys, so
// the leak remains recoverable. Terminalizing would otherwise make it
// permanent — a terminal run rejects every later Close, Reclaim, and
// RecordResource — and would hide the leak behind the caller's outcome. The
// caller fixes the underlying problem and closes again; the retry skips the
// already-removed entries and re-attempts only the unverified ones.
//
// The terminal write is one final transaction that also revalidates the
// resource set against the preflight snapshot: every swept entry must be in the
// exactly allowed state the sweep produced for it, every untouched entry must
// be unchanged, and no entry may have appeared or disappeared. Anything else is
// a resource-set change, and the run stays resumable rather than terminal.
//
// Close requires a non-nil context. The caller owns the deadline for any
// external verifier, because Close cannot know how long real cleanup takes.
//
// reason is untrusted text: it is redacted and bounded before persistence.
func (m *Manager) Close(
	ctx context.Context,
	runID string,
	outcome domain.RunOutcome,
	reason string,
) (domain.RunRecord, error) {
	if ctx == nil {
		return domain.RunRecord{}, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunClose,
			Detail: detailContextRequired,
		}
	}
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
	managed, err := m.closeResources(ctx, runID, rec.Lease, resources, order)
	if err != nil {
		return domain.RunRecord{}, err
	}
	// Refuse to terminalize while any resource is unverified. Writing the
	// terminal record here would make the leak unrecoverable: a terminal run
	// rejects every later Close, Reclaim, and RecordResource, so the resource
	// that could not be verified could never be removed through the API again,
	// and the caller's COMPLETED outcome would hide it. Instead the run stays
	// resumable — the sweep's durable progress (verified removals, recorded
	// failures) is kept, no terminal record is written, and a classified error
	// tells the caller to fix the underlying problem and close again. The retry
	// skips already-removed entries and re-attempts only the unverified ones.
	if unverified := unverifiedResourceKeys(managed); len(unverified) > 0 {
		detail := "close incomplete: " + strconv.Itoa(len(unverified)) +
			" resource(s) could not be verified as removed: " + strings.Join(unverified, ", ")
		return domain.RunRecord{}, &domain.RunError{
			Kind:   domain.ErrorKindCommandFailed,
			Op:     opRunClose,
			Detail: redact.RedactString(detail),
		}
	}
	return m.finalizeClose(ctx, runID, rec.Lease, outcome, reason, resources, managed)
}

// unverifiedResourceKeys returns the sorted ledger keys whose verification
// failed in the most recent sweep. A key the sweep removed, or one a
// concurrent close already removed, is not unverified and is not listed.
func unverifiedResourceKeys(managed map[string]closeMutation) []string {
	keys := make([]string, 0, len(managed))
	for key, mutation := range managed {
		if mutation.closeError != nil {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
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
// never a silent renewal. It is the single renewal; Run is the loop built on
// the same store operation for a run the caller is actively working.
//
// The durable lease is re-read, so the holder check is what keeps the claim
// honest: a stale caller that re-reads a run another holder has reclaimed must
// be refused, not hand the new holder's generation back to it. Only this
// manager's own lease is renewed; an unleased run is left to the store, which
// classifies it as LEASE_NOT_OWNED.
func (m *Manager) Heartbeat(ctx context.Context, runID string) error {
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return err
	}
	if rec.Lease != nil && rec.Lease.Holder != m.holder {
		return &domain.RunError{
			Kind:   domain.ErrorKindLeaseNotOwned,
			Op:     opRunHeartbeat,
			Detail: "the run's lease is held by another holder",
		}
	}
	return m.store.Heartbeat(ctx, runID, rec.Lease, m.ttl)
}

// RunSummary is what a completed heartbeat loop did. It carries no durable
// state of its own: the store is the authority for the lease the loop renewed,
// and this only reports how many renewals the loop committed and the span it
// covered, both measured with the manager's injected clock.
type RunSummary struct {
	RunID     string
	Renewals  int
	StartedAt time.Time
	StoppedAt time.Time
}

// Run keeps a live run's lease renewed until something stops it, so a caller
// can hold a run for the length of its work without hand-driving renewals. It
// renews once immediately, then once per interval, waiting between renewals on
// the configured gate.
//
// Run never returns nil on a lost lease. Every exit is a classified error and
// the kind names the reason the loop ended, because a caller that ignored a
// silent nil would believe its run is still owned when it is not:
//
//   - the caller cancelling ctx is CANCELLED, and ctx exceeding its deadline
//     is TIMEOUT;
//   - a lapsed lease is LEASE_EXPIRED, and a run reclaimed by another holder
//     is STALE_LEASE — the loop never spins on a lease it no longer owns;
//   - a run another path terminalized is TERMINAL_IMMUTABLE;
//   - a store shut down underneath the loop is STORE_CLOSED.
//
// The request is validated before the first renewal, so a nil context, a
// terminal run, an unleased run, or an interval at or beyond the lease TTL
// writes nothing and invokes no renewal. An interrupted loop leaves the
// durable lease exactly as it was, so restarting Run resumes the run after
// Reclaim.
func (m *Manager) Run(ctx context.Context, runID string) (RunSummary, error) {
	if ctx == nil {
		return RunSummary{}, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunHeartbeat,
			Detail: detailContextRequired,
		}
	}
	summary := RunSummary{RunID: runID, StartedAt: m.now().UTC()}
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return summary.withStop(m.now()), err
	}
	if err := validateRunRequest(rec, opRunHeartbeat); err != nil {
		return summary.withStop(m.now()), err
	}
	interval, err := m.heartbeatInterval()
	if err != nil {
		return summary.withStop(m.now()), err
	}
	// The lease the preflight read is presented on every renewal: identity and
	// generation are what the fence compares, and neither changes while this
	// holder owns the run.
	lease := rec.Lease
	wait := m.heartbeatGate(interval)
	defer wait.stop()

	for {
		if err := m.store.Heartbeat(ctx, runID, lease, m.ttl); err != nil {
			return summary.withStop(m.now()), err
		}
		summary.Renewals++
		if err := wait.next(ctx); err != nil {
			return summary.withStop(m.now()), classifyContextFailure(opRunHeartbeat, err)
		}
	}
}

// heartbeatWait is one loop's pause between renewals: a function that blocks
// until the next renewal is due, and a release for the pause's resources.
type heartbeatWait struct {
	next func(ctx context.Context) error
	stop func()
}

// heartbeatGate builds the loop's pause from Options. An injected gate is used
// as given; otherwise one ticker is created for the loop's whole life, because
// an interval is a period and a fresh ticker per iteration would drift.
func (m *Manager) heartbeatGate(interval time.Duration) heartbeatWait {
	if m.gate != nil {
		return heartbeatWait{next: m.gate, stop: func() {}}
	}
	ticker := time.NewTicker(interval)
	return heartbeatWait{
		next: func(ctx context.Context) error {
			select {
			case <-ticker.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		stop: ticker.Stop,
	}
}

// withStop stamps the loop's exit time. The clock is the manager's injected
// one, so a caller that advances it sees the span it drove.
func (s RunSummary) withStop(now time.Time) RunSummary {
	s.StoppedAt = now
	return s
}

// validateRunRequest rejects starting a heartbeat loop against a run that has
// no lease to renew: a terminal run has already released its lease, and an
// unleased run never acquired one. Both are classified failures rather than a
// loop that immediately exhausts itself against the store.
func validateRunRequest(current domain.RunRecord, op string) error {
	if current.Status.IsTerminal() {
		return &domain.RunError{Kind: domain.ErrorKindTerminalImmutable, Op: op, Detail: "a terminal run has no lease to renew"}
	}
	if current.Lease == nil {
		return &domain.RunError{Kind: domain.ErrorKindLeaseNotOwned, Op: op, Detail: "run has no lease to renew"}
	}
	return nil
}

// heartbeatInterval resolves the loop interval from Options and the lease TTL.
// Zero means a third of the TTL; a configured value must sit inside the slot,
// so a caller cannot configure a loop that lets its own lease lapse. A TTL too
// short to be divided into thirds is refused rather than silently becoming a
// zero interval, which would panic the ticker instead of failing classified.
func (m *Manager) heartbeatInterval() (time.Duration, error) {
	refuse := func(detail string) (time.Duration, error) {
		return 0, &domain.RunError{Kind: domain.ErrorKindInvalidLease, Op: opRunHeartbeat, Detail: detail}
	}
	if m.interval > 0 {
		if m.interval >= m.ttl {
			return refuse("heartbeat interval must be below the lease TTL")
		}
		return m.interval, nil
	}
	interval := m.ttl / 3
	if interval <= 0 {
		return refuse("the lease TTL is too short to renew")
	}
	return interval, nil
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
// bounded by the caller. reconciled is set only by Reconcile and stays false
// for Finish and Close, so the terminal record states how the run ended rather
// than guessing from the events.
func (m *Manager) finishLocked(tx *runstore.RunTx, current domain.RunRecord, outcome domain.RunOutcome, reason string, reconciled bool) (domain.RunRecord, error) {
	now := m.now().UTC()
	current.Status = outcome.Status()
	current.Terminal = &domain.TerminalRecord{
		Outcome:    outcome,
		FinishedAt: now,
		Reason:     reason,
		Reconciled: reconciled,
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
		finished, err = m.finishLocked(tx, current, outcome, reason, false)
		return err
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return finished, nil
}

// Reconcile writes the terminal ERROR record for a run whose holder has
// crashed. It is the operator's crash-recovery path: the lease lapsed, the
// holder is not coming back, and the run must not be left RUNNING forever.
//
// The preflight refuses anything that is not a clear crash: a terminal run
// (TERMINAL_IMMUTABLE, so a second reconcile is a no-op), a run whose lease is
// still live (LEASE_NOT_OWNED), and a run that never held a lease
// (INVALID_RECORD). The live-lease check is the fence: the store's fence
// compares generations, not holder identity, so a caller who merely read the
// record can present a lease that passes — reconciliation refuses it here
// instead of terminating a run its holder is still heartbeating. The same
// refusal covers a run another holder reclaimed after the crash: a live lease
// is live whoever owns it.
//
// Reconciliation reclaims the lapsed lease first, exactly as Manager.Reclaim
// does, which repairs a torn ledger tail in the same critical section; the
// crashed holder's events may be missing from the tail, so this is not
// optional. The terminal write then appends RUN_RECONCILED and RUN_STATUS_CHANGED
// before the record, in one fenced transaction. Reconciliation never runs the
// resource sweep: leaked resources stay visible through unremoved ledger
// entries and the report, which is the honest picture of a crash. To clean
// them up, call Close on the reconciled run, which will treat the leftover
// entries as an unfinished close.
//
// Reconciling a live-but-slow holder is accepted, deliberately: lapsed is the
// only crash signal available, and it is the same rule Reclaim uses.
// reason is untrusted text and is redacted and bounded before it is persisted.
func (m *Manager) Reconcile(ctx context.Context, runID string, reason string) (domain.RunRecord, error) {
	if ctx == nil {
		return domain.RunRecord{}, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunReconcile,
			Detail: detailContextRequired,
		}
	}
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return domain.RunRecord{}, err
	}
	if err := validateTerminalRequest(rec, domain.RunOutcomeError, opRunReconcile); err != nil {
		return domain.RunRecord{}, err
	}
	if err := validateReconcileRequest(rec, m.now()); err != nil {
		return domain.RunRecord{}, err
	}
	reason = redact.RedactBound(reason, domain.MaxTerminalReasonLen)

	// Reclaim the lapsed lease: it installs a new generation and repairs a
	// torn ledger tail in one fenced section, which is the supported recovery
	// path for a crashed holder. From here on this manager owns the run until
	// the terminal write clears the lease.
	reclaimed, _, err := m.store.ReclaimLease(ctx, runID, m.holder, m.ttl)
	if err != nil {
		return domain.RunRecord{}, err
	}
	var reconciled domain.RunRecord
	err = m.store.Mutate(ctx, runID, reclaimed, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := validateTerminalRequest(current, domain.RunOutcomeError, opRunReconcile); err != nil {
			return err
		}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventReconciled, "outcome=ERROR")); err != nil {
			return err
		}
		if err := tx.AppendEvent(m.event(state.LastSeq+2, domain.RunEventStatusChanged,
			string(current.Status)+" -> "+string(domain.RunStatusError))); err != nil {
			return err
		}
		reconciled, err = m.finishLocked(tx, current, domain.RunOutcomeError, reason, true)
		return err
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return reconciled, nil
}

// validateReconcileRequest refuses to reconcile a run whose holder is not a
// crashed holder. It is deliberately separate from the terminal-request check:
// a live lease is legal for the transition preflight, so it is refused here
// with its own classified failure instead.
func validateReconcileRequest(rec domain.RunRecord, now time.Time) error {
	if rec.Lease == nil {
		return &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunReconcile,
			Detail: "run has no lease to reconcile",
		}
	}
	if !rec.Lease.Expired(now) {
		return &domain.RunError{
			Kind:   domain.ErrorKindLeaseNotOwned,
			Op:     opRunReconcile,
			Detail: "the run's lease is still live; its holder has not crashed",
		}
	}
	return nil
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
// resumes from them. The returned map carries, per key this sweep touched, the
// exact final state that key is allowed to be in at the final transaction —
// not merely the fact that the sweep attempted it. Entries already removed in
// the preflight snapshot are skipped and left absent from the map, so they must
// stay byte-identical to that snapshot.
func (m *Manager) closeResources(ctx context.Context, runID string, lease *domain.Lease,
	resources []domain.LedgerResource, order []string) (map[string]closeMutation, error) {
	byKey := make(map[string]domain.LedgerResource, len(resources))
	for _, res := range resources {
		byKey[res.Key] = res
	}
	managed := make(map[string]closeMutation, len(resources))
	for _, key := range order {
		if err := ctx.Err(); err != nil {
			return nil, classifyContextFailure(opRunClose, err)
		}
		res, ok := byKey[key]
		if !ok {
			return nil, &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: "resource key not found in the ledger"}
		}
		if res.RemovedAt != nil {
			// Verified removal is already durable: no verifier call and no
			// duplicate removal event on a resumed close.
			continue
		}

		// Renew the lease before each resource. The sweep runs the verifier
		// and the removal for every entry while holding the lease captured at
		// preflight, and a slow verifier (a degraded daemon, many resources)
		// can outlive the lease TTL — after which the next RemoveResource
		// would fail LEASE_EXPIRED and abort a close that was making real
		// progress. Renewing per resource keeps the lease alive for the whole
		// sweep; if the lease was genuinely lost (reclaimed or expired), the
		// renewal fails classified and the sweep stops rather than writing
		// into a run it no longer owns.
		if err := m.store.Heartbeat(ctx, runID, lease, m.ttl); err != nil {
			return nil, err
		}

		var verifyErr error
		if m.verify != nil {
			verifyErr = m.verify(ctx, res)
		}
		if verifyErr != nil {
			mutation, err := m.recordCloseFailure(ctx, runID, lease, key, verifyErr)
			if err != nil {
				return nil, err
			}
			managed[key] = mutation
			continue
		}
		if err := m.store.RemoveResource(ctx, runID, lease, key, m.now().UTC(), true, nil); err != nil {
			return nil, err
		}
		managed[key] = closeMutation{removed: true}
	}
	return managed, nil
}

// recordCloseFailure marks one resource's failed verification durably without
// pretending it was removed: the entry keeps RemovedAt nil and
// VerifiedRemoved false, carries a bounded redacted close error, and gets a
// LEDGER_RESOURCE_CLOSE_FAILED event in the same critical section. The event
// records only the validated key and error kind; the redacted message stays on
// the ledger entry.
//
// It returns the postcondition the final transaction must then see for this
// key. A concurrent holder that already removed the entry between the failed
// verification and this write leaves a verified removal, which the sweep
// reports as a removal rather than inventing a failure for a resource that is
// gone; an entry no longer in the ledger is a classified failure.
func (m *Manager) recordCloseFailure(ctx context.Context, runID string, lease *domain.Lease, key string, cause error) (closeMutation, error) {
	kind := classifyCloseFailure(cause)
	message := redact.RedactBound(cause.Error(), domain.MaxEventDetailLen)
	recorded := &domain.ReportError{Kind: kind, Message: message}
	var mutation closeMutation
	err := m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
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
				// A concurrent close already removed it: nothing to record, and
				// the durable entry is already the accepted verified removal.
				mutation = closeMutation{removed: true}
				return nil
			}
			set[i].CloseError = recorded
			found = true
			break
		}
		if !found {
			return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: "resource key not found in the ledger"}
		}
		if err := tx.WriteResources(set); err != nil {
			return err
		}
		mutation = closeMutation{closeError: recorded}
		state, err := tx.LedgerState()
		if err != nil {
			return err
		}
		return tx.AppendEvent(m.event(state.LastSeq+1, domain.RunEventResourceCloseFailed, "key="+key+" kind="+string(kind)))
	})
	if err != nil {
		return closeMutation{}, err
	}
	return mutation, nil
}

// finalizeClose writes the close-finished and status-change events and the
// terminal record in one fenced critical section. The transition and the
// resource set are revalidated first, so two concurrent closes have exactly
// one terminal winner and a store-side change outside the sweep cannot be
// silently terminalized.
func (m *Manager) finalizeClose(ctx context.Context, runID string, lease *domain.Lease,
	outcome domain.RunOutcome, reason string, original []domain.LedgerResource, managed map[string]closeMutation) (domain.RunRecord, error) {
	var closed domain.RunRecord
	err := m.store.Mutate(ctx, runID, lease, func(tx *runstore.RunTx) error {
		current, err := tx.ReadRecord()
		if err != nil {
			return err
		}
		if err := validateTerminalRequest(current, outcome, opRunClose); err != nil {
			return err
		}
		finalSet, err := tx.ReadResources()
		if err != nil {
			return err
		}
		if err := validateCloseSetFinal(original, finalSet, managed); err != nil {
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
		closed, err = m.finishLocked(tx, current, outcome, reason, false)
		return err
	})
	if err != nil {
		return domain.RunRecord{}, err
	}
	return closed, nil
}

// validateCloseSetFinal refuses terminalizing against a resource set that
// differs from the one the sweep planned from. Each preflight entry must still
// be present, no key may have been added or dropped, unmanaged entries must be
// exactly the entry the sweep read, and an entry the sweep touched must be in
// the one final state that sweep was entitled to produce for it. Membership in
// managed is never enough: an entry that was swept but then edited by someone
// else is indistinguishable, from the terminal record's point of view, from a
// resource that leaked. The caller holds the store lock, so the check and the
// terminal write are one durable decision.
func validateCloseSetFinal(original, current []domain.LedgerResource, managed map[string]closeMutation) error {
	if len(current) != len(original) {
		return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: detailResourceSetChanged}
	}
	currentByKey := make(map[string]domain.LedgerResource, len(current))
	for _, res := range current {
		currentByKey[res.Key] = res
	}
	for _, before := range original {
		after, ok := currentByKey[before.Key]
		if !ok {
			return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: detailResourceSetChanged}
		}
		// A swept entry must match the one postcondition its sweep produced; an
		// untouched entry must match its preflight snapshot exactly.
		if mutation, ok := managed[before.Key]; ok {
			if matchesCloseMutation(before, after, mutation) {
				continue
			}
			return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: detailResourceSetChanged}
		}
		if sameLedgerResource(before, after) {
			continue
		}
		return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opRunClose, Detail: detailResourceSetChanged}
	}
	return nil
}

// matchesCloseMutation reports whether after is exactly the postcondition the
// sweep was allowed to produce: the identity fields untouched, then either a
// verified removal with no close error or an unremoved entry carrying the
// recorded error and nothing else.
func matchesCloseMutation(before, after domain.LedgerResource, mutation closeMutation) bool {
	if !sameLedgerIdentity(before, after) {
		return false
	}
	if mutation.removed {
		return after.RemovedAt != nil && after.VerifiedRemoved && after.CloseError == nil
	}
	if mutation.closeError == nil {
		// A sweep that recorded no outcome for this key has no postcondition
		// to match, so nothing can satisfy it.
		return false
	}
	return after.RemovedAt == nil &&
		!after.VerifiedRemoved &&
		after.CloseError != nil &&
		*after.CloseError == *mutation.closeError
}

// sameLedgerIdentity compares the fields no close transition may rewrite. A
// sweep that removes a resource, or records why it could not, is entitled to
// change the removal and error fields only: key, kind, creation time and the
// dependency edges are the resource's identity, and a close that finds them
// different is looking at a different resource than it swept.
func sameLedgerIdentity(before, after domain.LedgerResource) bool {
	if before.Key != after.Key || before.Kind != after.Kind || !before.CreatedAt.Equal(after.CreatedAt) {
		return false
	}
	return slices.Equal(before.DependsOn, after.DependsOn)
}

func sameLedgerResource(before, after domain.LedgerResource) bool {
	if !sameLedgerIdentity(before, after) {
		return false
	}
	if (before.RemovedAt == nil) != (after.RemovedAt == nil) {
		return false
	}
	if before.RemovedAt != nil && !before.RemovedAt.Equal(*after.RemovedAt) {
		return false
	}
	if before.VerifiedRemoved != after.VerifiedRemoved {
		return false
	}
	if (before.CloseError == nil) != (after.CloseError == nil) {
		return false
	}
	if before.CloseError != nil && *before.CloseError != *after.CloseError {
		return false
	}
	return true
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
// error and otherwise maps context failures and unknown causes. An OCI
// failure keeps its frozen kind where the domain vocabulary has an
// equivalent (the ADR-7 attribute rule); the rest collapse to
// COMMAND_FAILED with the OCI text preserved in the recorded message.
func classifyCloseFailure(err error) domain.ErrorKind {
	var storeErr *runstore.Error
	if errors.As(err, &storeErr) {
		return storeErr.Kind
	}
	var runErr *domain.RunError
	if errors.As(err, &runErr) {
		return runErr.Kind
	}
	if kind := oci.KindOf(err); kind.IsValid() {
		return failureKindToDomain(kind)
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

// failureKindToDomain maps the frozen OCI kinds onto the domain vocabulary
// for the ledger's recorded close error. Every frozen kind is listed: the
// ones without a domain equivalent collapse to COMMAND_FAILED (their OCI
// text survives in the recorded message).
func failureKindToDomain(kind oci.FailureKind) domain.ErrorKind {
	switch kind {
	case oci.FailureKindTimeout:
		return domain.ErrorKindTimeout
	case oci.FailureKindCancelled:
		return domain.ErrorKindCancelled
	case oci.FailureKindDaemonUnavailable:
		return domain.ErrorKindDaemonUnavailable
	case oci.FailureKindImageNotFound,
		oci.FailureKindPullFailed,
		oci.FailureKindDigestMismatch,
		oci.FailureKindPlatformMismatch,
		oci.FailureKindInvalidSpec,
		oci.FailureKindCreateFailed,
		oci.FailureKindStartFailed,
		oci.FailureKindInspectFailed,
		oci.FailureKindStopFailed,
		oci.FailureKindRemoveFailed,
		oci.FailureKindOOMKilled:
		return domain.ErrorKindCommandFailed
	}
	return domain.ErrorKindCommandFailed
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

// RecordResource records one ledger resource before it exists (the ADR-9
// ordering): the durable entry is written under the run's current lease
// first, and only then may the caller create the underlying object.
// Terminal runs refuse (TERMINAL_IMMUTABLE); the store enforces the same
// fence, the duplicate-key rule, and that dependencies already exist, so
// reverse-dependency close order is well-defined from the first write.
// A nil context is refused like every other manager operation.
func (m *Manager) RecordResource(ctx context.Context, runID string, res domain.LedgerResource) error {
	if ctx == nil {
		return &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunRecordResource,
			Detail: detailContextRequired,
		}
	}
	rec, err := m.store.ReadRecord(ctx, runID)
	if err != nil {
		return err
	}
	if rec.Status.IsTerminal() {
		return &domain.RunError{
			Kind:   domain.ErrorKindTerminalImmutable,
			Op:     opRunRecordResource,
			Detail: "cannot record a resource on a terminal run",
		}
	}
	return m.store.AddResource(ctx, runID, rec.Lease, res)
}

// List returns the public report of every run in the store, in the sorted
// run-id order the store's listing provides. It fails closed: one unreadable
// or corrupt record fails the whole listing with the classified error,
// because a listing that silently dropped a run would misreport the durable
// state. A nil context is refused like every other manager operation.
func (m *Manager) List(ctx context.Context) (domain.RunListReport, error) {
	if ctx == nil {
		return domain.RunListReport{}, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opRunList,
			Detail: detailContextRequired,
		}
	}
	ids, err := m.store.ListRuns(ctx)
	if err != nil {
		return domain.RunListReport{}, err
	}
	reports := make([]domain.RunReport, 0, len(ids))
	for _, id := range ids {
		rec, err := m.store.ReadRecord(ctx, id)
		if err != nil {
			return domain.RunListReport{}, err
		}
		reports = append(reports, domain.NewRunReport(rec))
	}
	return domain.NewRunListReport(reports), nil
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
