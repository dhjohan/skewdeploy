package domain

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Durable run state schema versions for the M1 contract layer. The run
// record, the append-only event ledger, the resource ledger, and the public
// run report are versioned independently so a later tier can migrate one
// without freezing the others.
const (
	RunSchemaVersion       = "skewdeploy.run.v1"
	RunEventsSchemaVersion = "skewdeploy.run-events.v1"
	LedgerSchemaVersion    = "skewdeploy.ledger.v1"
	RunReportSchemaVersion = "skewdeploy.run-report.v1"
	RunListSchemaVersion   = "skewdeploy.run-list.v1"
)

// Bounded field limits for durable run state. Every persisted string is
// bounded so unbounded untrusted text cannot be serialized into state.
//
// The free-text bounds (MaxEventDetailLen, MaxTerminalReasonLen) are counted
// in runes, matching internal/redact, which bounds sanitized output by runes.
// A multi-byte reason or detail therefore occupies its rune count against the
// bound regardless of how many bytes it encodes to; the physical file-size
// limits (runstore maxRecordBytes / maxEventBytes) remain byte-based and are
// the backstop that keeps the encoded document small. The identity bounds
// (run id, lease holder, ledger key and kind) are charset-restricted to
// ASCII, so for those a byte count and a rune count are the same number.
const (
	RunIDMinLen = 8
	RunIDMaxLen = 64

	MaxLeaseHolderLen     = 64
	MaxEventDetailLen     = 512
	MaxTerminalReasonLen  = 512
	MaxLedgerKeyLen       = 128
	MaxLedgerKindLen      = 64
	MaxLedgerDependencies = 32
	MaxEventsPerRun       = 4096

	// MaxResourcesPerRun bounds the durable resource set of one run. The set is
	// persisted as one whole-set document, so the bound keeps both the encoded
	// file and the recovery work per run bounded.
	MaxResourcesPerRun = 64
)

// Additional stable infrastructure error kinds for durable run state.
const (
	ErrorKindInvalidRunID      ErrorKind = "INVALID_RUN_ID"
	ErrorKindInvalidTransition ErrorKind = "INVALID_TRANSITION"
	ErrorKindTerminalImmutable ErrorKind = "TERMINAL_IMMUTABLE"
	ErrorKindLeaseNotOwned     ErrorKind = "LEASE_NOT_OWNED"
	ErrorKindLeaseExpired      ErrorKind = "LEASE_EXPIRED"
	ErrorKindRecordNotFound    ErrorKind = "RECORD_NOT_FOUND"
	ErrorKindStoreLocked       ErrorKind = "STORE_LOCKED"
	ErrorKindStaleLease        ErrorKind = "STALE_LEASE"
	ErrorKindInvalidLease      ErrorKind = "INVALID_LEASE"
	ErrorKindInvalidRecord     ErrorKind = "INVALID_RECORD"
	ErrorKindRunExists         ErrorKind = "RUN_EXISTS"
	ErrorKindStoreIOFailed     ErrorKind = "STORE_IO_FAILED"
	// ErrorKindDaemonUnavailable is returned when the container daemon
	// could not be reached during verified cleanup (M2 close verifiers).
	ErrorKindDaemonUnavailable ErrorKind = "DAEMON_UNAVAILABLE"

	// ErrorKindStoreClosed is returned by every run-store operation once its
	// Store has been closed, so a caller that holds a stale handle gets a
	// classified failure instead of an unclassified filesystem error from a
	// closed state root.
	ErrorKindStoreClosed ErrorKind = "STORE_CLOSED"
)

// opRun is the stable operation name used by classified run failures.
const opRun = "run"

// RunStatus is the durable lifecycle status of one run. COMPLETED, FAILED,
// CANCELLED, and ERROR are terminal. A terminal status describes run
// ownership only and is never a compatibility verdict.
type RunStatus string

const (
	RunStatusCreated    RunStatus = "CREATED"
	RunStatusRunning    RunStatus = "RUNNING"
	RunStatusCancelling RunStatus = "CANCELLING"
	RunStatusCompleted  RunStatus = "COMPLETED"
	RunStatusFailed     RunStatus = "FAILED"
	RunStatusCancelled  RunStatus = "CANCELLED"
	RunStatusError      RunStatus = "ERROR"
)

// runTransitions is the complete allowed-transition table. Any pair absent
// from this table fails closed.
var runTransitions = map[RunStatus][]RunStatus{
	RunStatusCreated:    {RunStatusRunning},
	RunStatusRunning:    {RunStatusCancelling, RunStatusCompleted, RunStatusFailed, RunStatusError},
	RunStatusCancelling: {RunStatusCancelled, RunStatusError},
}

// IsTerminal reports whether the status is immutable once durably written.
func (s RunStatus) IsTerminal() bool {
	switch s {
	case RunStatusCompleted, RunStatusFailed, RunStatusCancelled, RunStatusError:
		return true
	case RunStatusCreated, RunStatusRunning, RunStatusCancelling:
		return false
	default:
		return false
	}
}

// IsValid reports whether the status is a known lifecycle status.
func (s RunStatus) IsValid() bool {
	switch s {
	case RunStatusCreated, RunStatusRunning, RunStatusCancelling,
		RunStatusCompleted, RunStatusFailed, RunStatusCancelled, RunStatusError:
		return true
	default:
		return false
	}
}

// AllowsTransition reports whether the table permits from -> to. Terminal
// sources never allow a transition.
func (s RunStatus) AllowsTransition(to RunStatus) bool {
	if s.IsTerminal() {
		return false
	}
	for _, allowed := range runTransitions[s] {
		if allowed == to {
			return true
		}
	}
	return false
}

// RunOutcome is the durable terminal outcome recorded by Run.Close.
type RunOutcome string

const (
	RunOutcomeCompleted RunOutcome = "COMPLETED"
	RunOutcomeFailed    RunOutcome = "FAILED"
	RunOutcomeCancelled RunOutcome = "CANCELLED"
	RunOutcomeError     RunOutcome = "ERROR"
)

// IsValid reports whether the outcome is a known terminal outcome.
func (o RunOutcome) IsValid() bool {
	switch o {
	case RunOutcomeCompleted, RunOutcomeFailed, RunOutcomeCancelled, RunOutcomeError:
		return true
	default:
		return false
	}
}

// Status returns the terminal status that owns this outcome.
func (o RunOutcome) Status() RunStatus {
	switch o {
	case RunOutcomeCompleted:
		return RunStatusCompleted
	case RunOutcomeFailed:
		return RunStatusFailed
	case RunOutcomeCancelled:
		return RunStatusCancelled
	case RunOutcomeError:
		return RunStatusError
	default:
		return RunStatusError
	}
}

// RunError is a classified durable-run failure. Infrastructure failure is
// never serialized as run success.
type RunError struct {
	Kind   ErrorKind
	Op     string
	Detail string
}

// Error renders a bounded, single-line failure message. The message is never
// empty so a failure cannot be mistaken for success.
func (e *RunError) Error() string {
	op := e.Op
	if op == "" {
		op = opRun
	}
	if e.Detail == "" {
		return op
	}
	return op + ": " + e.Detail
}

func newRunError(kind ErrorKind, detail string) *RunError {
	return &RunError{Kind: kind, Op: opRun, Detail: detail}
}

// ValidateRunTransition classifies one requested status transition. A
// transition away from a terminal status returns TERMINAL_IMMUTABLE; any
// other disallowed pair returns INVALID_TRANSITION.
func ValidateRunTransition(from, to RunStatus) error {
	if !from.IsValid() {
		return newRunError(ErrorKindInvalidTransition, "unknown source status "+string(from))
	}
	if !to.IsValid() {
		return newRunError(ErrorKindInvalidTransition, "unknown target status "+string(to))
	}
	if from.IsTerminal() {
		return newRunError(ErrorKindTerminalImmutable, "terminal status "+string(from)+" is immutable")
	}
	if !from.AllowsTransition(to) {
		return newRunError(ErrorKindInvalidTransition, string(from)+" cannot transition to "+string(to))
	}
	return nil
}

// NormalizeRunID validates one server-generated run identifier. Identifiers
// are single lowercase path segments; anything that could escape the run
// directory is rejected.
func NormalizeRunID(id string) (string, error) {
	if len(id) < RunIDMinLen || len(id) > RunIDMaxLen {
		return "", newRunError(ErrorKindInvalidRunID, "run id length is out of bounds")
	}
	if id != strings.ToLower(id) {
		return "", newRunError(ErrorKindInvalidRunID, "run id must be lowercase")
	}
	if strings.HasPrefix(id, "-") || strings.HasSuffix(id, "-") {
		return "", newRunError(ErrorKindInvalidRunID, "run id must not start or end with a hyphen")
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		default:
			return "", newRunError(ErrorKindInvalidRunID, "run id contains an unsupported character")
		}
	}
	return id, nil
}

// Lease is the durable ownership record for a live run. It is produced by
// atomic directory creation, never by trusting a process id.
type Lease struct {
	Holder          string    `json:"holder"`
	AcquiredAt      time.Time `json:"acquiredAt"`
	LastHeartbeatAt time.Time `json:"lastHeartbeatAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
	Generation      uint64    `json:"generation"`
}

// Expired reports whether the lease lapsed at the given instant.
func (l Lease) Expired(now time.Time) bool {
	return !now.Before(l.ExpiresAt)
}

// ValidateLease classifies a malformed or unbounded lease.
func ValidateLease(l *Lease) error {
	if l == nil {
		return newRunError(ErrorKindInvalidLease, "lease is required")
	}
	if len(l.Holder) == 0 || len(l.Holder) > MaxLeaseHolderLen {
		return newRunError(ErrorKindInvalidLease, "lease holder is missing or out of bounds")
	}
	for _, r := range l.Holder {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		default:
			return newRunError(ErrorKindInvalidLease, "lease holder contains an unsupported character")
		}
	}
	if l.AcquiredAt.IsZero() || l.LastHeartbeatAt.IsZero() || l.ExpiresAt.IsZero() {
		return newRunError(ErrorKindInvalidLease, "lease timestamps are incomplete")
	}
	if l.LastHeartbeatAt.Before(l.AcquiredAt) {
		return newRunError(ErrorKindInvalidLease, "lease heartbeat precedes acquisition")
	}
	if !l.ExpiresAt.After(l.LastHeartbeatAt) {
		return newRunError(ErrorKindInvalidLease, "lease expiry must follow the last heartbeat")
	}
	if l.Generation == 0 {
		return newRunError(ErrorKindInvalidLease, "lease generation must be positive")
	}
	return nil
}

// TerminalRecord is the immutable terminal outcome of a run. Reconciled is
// set only by crash reconciliation and never by a normal close.
type TerminalRecord struct {
	Outcome    RunOutcome `json:"outcome"`
	FinishedAt time.Time  `json:"finishedAt"`
	Reason     string     `json:"reason,omitempty"`
	Reconciled bool       `json:"reconciled,omitempty"`
}

// RunRecord is the durable run record persisted as run.json.
type RunRecord struct {
	SchemaVersion string          `json:"schemaVersion"`
	RunID         string          `json:"runId"`
	Status        RunStatus       `json:"status"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	Lease         *Lease          `json:"lease,omitempty"`
	Terminal      *TerminalRecord `json:"terminal,omitempty"`
	Error         *ReportError    `json:"error,omitempty"`
}

// NewRunRecord returns the initial CREATED record for one run identifier.
func NewRunRecord(runID string, now time.Time) (RunRecord, error) {
	normalized, err := NormalizeRunID(runID)
	if err != nil {
		return RunRecord{}, err
	}
	if now.IsZero() {
		return RunRecord{}, newRunError(ErrorKindInvalidRecord, "creation time is required")
	}
	return RunRecord{
		SchemaVersion: RunSchemaVersion,
		RunID:         normalized,
		Status:        RunStatusCreated,
		CreatedAt:     now.UTC(),
		UpdatedAt:     now.UTC(),
	}, nil
}

// ValidateRunRecord classifies a record read back from durable state. A
// record that fails validation is treated as infrastructure failure, never
// as a usable run.
func ValidateRunRecord(r RunRecord) error {
	if _, err := NormalizeRunID(r.RunID); err != nil {
		return err
	}
	if r.SchemaVersion != RunSchemaVersion {
		return newRunError(ErrorKindInvalidRecord, "unexpected run schema version")
	}
	if !r.Status.IsValid() {
		return newRunError(ErrorKindInvalidRecord, "unknown run status")
	}
	if r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() {
		return newRunError(ErrorKindInvalidRecord, "run timestamps are incomplete")
	}
	if r.UpdatedAt.Before(r.CreatedAt) {
		return newRunError(ErrorKindInvalidRecord, "updatedAt precedes createdAt")
	}
	if r.Terminal == nil && r.Status.IsTerminal() {
		return newRunError(ErrorKindInvalidRecord, "terminal status requires a terminal record")
	}
	if r.Terminal != nil {
		if !r.Status.IsTerminal() {
			return newRunError(ErrorKindInvalidRecord, "terminal record on a non-terminal status")
		}
		if !r.Terminal.Outcome.IsValid() {
			return newRunError(ErrorKindInvalidRecord, "unknown terminal outcome")
		}
		if r.Terminal.Outcome.Status() != r.Status {
			return newRunError(ErrorKindInvalidRecord, "terminal outcome does not match status")
		}
		if r.Terminal.FinishedAt.IsZero() {
			return newRunError(ErrorKindInvalidRecord, "terminal finishedAt is required")
		}
		if r.Terminal.FinishedAt.Before(r.CreatedAt) {
			return newRunError(ErrorKindInvalidRecord, "terminal finishedAt precedes createdAt")
		}
		if utf8.RuneCountInString(r.Terminal.Reason) > MaxTerminalReasonLen {
			return newRunError(ErrorKindInvalidRecord, "terminal reason is out of bounds")
		}
	} else if r.Lease == nil && r.Status != RunStatusCreated {
		return newRunError(ErrorKindInvalidRecord, "non-terminal non-created status requires a lease")
	}
	if r.Lease != nil {
		if r.Status.IsTerminal() {
			return newRunError(ErrorKindInvalidLease, "terminal status must not carry a lease")
		}
		if err := ValidateLease(r.Lease); err != nil {
			return err
		}
	}
	if r.Error != nil && utf8.RuneCountInString(r.Error.Message) > MaxEventDetailLen {
		return newRunError(ErrorKindInvalidRecord, "run error message is out of bounds")
	}
	return nil
}

// RunEventType is the stable event ledger type.
type RunEventType string

const (
	RunEventCreated             RunEventType = "RUN_CREATED"
	RunEventStatusChanged       RunEventType = "RUN_STATUS_CHANGED"
	RunEventLeaseAcquired       RunEventType = "LEASE_ACQUIRED"
	RunEventLeaseHeartbeat      RunEventType = "LEASE_HEARTBEAT"
	RunEventLeaseReclaimed      RunEventType = "LEASE_RECLAIMED"
	RunEventResourceAdded       RunEventType = "LEDGER_RESOURCE_ADDED"
	RunEventResourceRemove      RunEventType = "LEDGER_RESOURCE_REMOVED"
	RunEventResourceCloseFailed RunEventType = "LEDGER_RESOURCE_CLOSE_FAILED"
	RunEventCloseStarted        RunEventType = "RUN_CLOSE_STARTED"
	RunEventCloseFinished       RunEventType = "RUN_CLOSE_FINISHED"
	RunEventReconciled          RunEventType = "RUN_RECONCILED"
)

// IsValid reports whether the event type is known.
func (t RunEventType) IsValid() bool {
	switch t {
	case RunEventCreated, RunEventStatusChanged, RunEventLeaseAcquired,
		RunEventLeaseHeartbeat, RunEventLeaseReclaimed, RunEventResourceAdded,
		RunEventResourceRemove, RunEventResourceCloseFailed,
		RunEventCloseStarted, RunEventCloseFinished, RunEventReconciled:
		return true
	default:
		return false
	}
}

// RunEvent is one append-only ledger line. Detail is caller-supplied
// untrusted text and must be redacted and bounded before persistence.
type RunEvent struct {
	Seq      uint64       `json:"seq"`
	TS       time.Time    `json:"ts"`
	Type     RunEventType `json:"type"`
	From     *RunStatus   `json:"from,omitempty"`
	To       *RunStatus   `json:"to,omitempty"`
	Detail   string       `json:"detail,omitempty"`
	Redacted bool         `json:"redacted"`
}

// ValidateRunEvent classifies one ledger line. prevSeq is the last persisted
// sequence number for the run, or zero when the ledger is empty.
func ValidateRunEvent(e RunEvent, prevSeq uint64) error {
	if e.Seq == 0 {
		return newRunError(ErrorKindInvalidRecord, "event sequence must be positive")
	}
	if e.Seq != prevSeq+1 {
		return newRunError(ErrorKindInvalidRecord, "event sequence is not contiguous")
	}
	if e.TS.IsZero() {
		return newRunError(ErrorKindInvalidRecord, "event timestamp is required")
	}
	if !e.Type.IsValid() {
		return newRunError(ErrorKindInvalidRecord, "unknown event type")
	}
	if utf8.RuneCountInString(e.Detail) > MaxEventDetailLen {
		return newRunError(ErrorKindInvalidRecord, "event detail is out of bounds")
	}
	if !e.Redacted {
		return newRunError(ErrorKindInvalidRecord, "event detail must be marked redacted")
	}
	if e.From != nil && !e.From.IsValid() {
		return newRunError(ErrorKindInvalidRecord, "unknown event source status")
	}
	if e.To != nil && !e.To.IsValid() {
		return newRunError(ErrorKindInvalidRecord, "unknown event target status")
	}
	return nil
}

// LedgerResource is one durable resource entry. An entry exists before the
// resource is created and is only marked removed after verified cleanup.
type LedgerResource struct {
	Key             string       `json:"key"`
	Kind            string       `json:"kind"`
	CreatedAt       time.Time    `json:"createdAt"`
	RemovedAt       *time.Time   `json:"removedAt,omitempty"`
	VerifiedRemoved bool         `json:"verifiedRemoved"`
	CloseError      *ReportError `json:"closeError,omitempty"`
	DependsOn       []string     `json:"dependsOn,omitempty"`
}

// ValidateLedgerResource classifies one ledger entry.
func ValidateLedgerResource(r LedgerResource) error {
	if len(r.Key) == 0 || len(r.Key) > MaxLedgerKeyLen {
		return newRunError(ErrorKindInvalidRecord, "ledger key is missing or out of bounds")
	}
	for _, ch := range r.Key {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_', ch == ':':
		default:
			return newRunError(ErrorKindInvalidRecord, "ledger key contains an unsupported character")
		}
	}
	if len(r.Kind) == 0 || len(r.Kind) > MaxLedgerKindLen {
		return newRunError(ErrorKindInvalidRecord, "ledger kind is missing or out of bounds")
	}
	for _, ch := range r.Kind {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
		default:
			return newRunError(ErrorKindInvalidRecord, "ledger kind contains an unsupported character")
		}
	}
	if r.CreatedAt.IsZero() {
		return newRunError(ErrorKindInvalidRecord, "ledger createdAt is required")
	}
	if len(r.DependsOn) > MaxLedgerDependencies {
		return newRunError(ErrorKindInvalidRecord, "ledger dependency count is out of bounds")
	}
	for _, dep := range r.DependsOn {
		if dep == r.Key {
			return newRunError(ErrorKindInvalidRecord, "ledger entry cannot depend on itself")
		}
	}
	if r.RemovedAt != nil {
		if r.RemovedAt.Before(r.CreatedAt) {
			return newRunError(ErrorKindInvalidRecord, "ledger removedAt precedes createdAt")
		}
		if !r.VerifiedRemoved {
			return newRunError(ErrorKindInvalidRecord, "removed ledger entry must be verified")
		}
	}
	if r.VerifiedRemoved && r.RemovedAt == nil {
		return newRunError(ErrorKindInvalidRecord, "verified removal requires removedAt")
	}
	if r.CloseError != nil && utf8.RuneCountInString(r.CloseError.Message) > MaxEventDetailLen {
		return newRunError(ErrorKindInvalidRecord, "ledger close error is out of bounds")
	}
	return nil
}

// ValidateNewLedgerResource classifies one entry that is about to be recorded
// by AddResource. An entry added to the ledger is the durable record of a
// resource that does not exist yet, so an entry that arrives already marked
// removed is a contradiction: recovery would find nothing to clean up, and the
// removal that should have been the accepted transition has already been
// consumed. The general ValidateLedgerResource contract deliberately accepts a
// consistent removed entry, because the update path needs to write one; the
// creation path needs the narrower rule.
func ValidateNewLedgerResource(r LedgerResource) error {
	if r.RemovedAt != nil || r.VerifiedRemoved || r.CloseError != nil {
		return newRunError(ErrorKindInvalidRecord, "a new ledger entry cannot already be removed")
	}
	return ValidateLedgerResource(r)
}

// ValidateLedgerResourceSet classifies one whole durable resource set. It
// enforces the per-entry contract through ValidateLedgerResource and adds the
// set-level rules that cannot be decided per entry: the count bound, key
// uniqueness, and dependency existence. A dependency is created before the
// resource that depends on it, so a DependsOn entry naming a key the set does
// not contain is a state-machine defect rather than a tolerable ordering
// detail.
func ValidateLedgerResourceSet(set []LedgerResource) error {
	if len(set) > MaxResourcesPerRun {
		return newRunError(ErrorKindCaptureLimit, "resource set is out of bounds")
	}
	keys := make(map[string]struct{}, len(set))
	for _, r := range set {
		if err := ValidateLedgerResource(r); err != nil {
			return err
		}
		if _, dup := keys[r.Key]; dup {
			return newRunError(ErrorKindInvalidRecord, "resource set contains a duplicate key")
		}
		keys[r.Key] = struct{}{}
	}
	for _, r := range set {
		for _, dep := range r.DependsOn {
			if _, known := keys[dep]; !known {
				return newRunError(ErrorKindInvalidRecord, "resource depends on a key the set does not contain")
			}
		}
	}
	return nil
}

// LedgerCloseOrder returns the deterministic order in which a validated
// resource set must be closed. DependsOn is a creation dependency, so a
// dependent closes before the resource it depends on. Ready keys are selected
// lexicographically, which makes the audit order independent of map iteration
// and of the order entries appear in the durable set.
//
// Already-removed entries remain part of the graph: the caller skips their
// cleanup, but pruning them here could turn a consistent set into a dangling
// dependency or hide a cycle. A cycle produces INVALID_RECORD and no order.
func LedgerCloseOrder(set []LedgerResource) ([]string, error) {
	if err := ValidateLedgerResourceSet(set); err != nil {
		return nil, err
	}

	byKey := make(map[string]LedgerResource, len(set))
	remaining := make(map[string]int, len(set))
	for _, r := range set {
		byKey[r.Key] = r
		remaining[r.Key] = 0
	}
	// A resource cannot close until every resource that depends on it has
	// closed. Count dependents, then release the dependency as each dependent
	// is emitted.
	for _, r := range set {
		for _, dep := range r.DependsOn {
			remaining[dep]++
		}
	}

	ready := make([]string, 0, len(set))
	for key, count := range remaining {
		if count == 0 {
			ready = append(ready, key)
		}
	}
	slices.Sort(ready)

	order := make([]string, 0, len(set))
	for len(ready) > 0 {
		key := ready[0]
		ready = ready[1:]
		order = append(order, key)
		for _, dep := range byKey[key].DependsOn {
			remaining[dep]--
			if remaining[dep] == 0 {
				ready = append(ready, dep)
				slices.Sort(ready)
			}
		}
	}

	if len(order) != len(set) {
		return nil, newRunError(ErrorKindInvalidRecord, "resource dependencies contain a cycle")
	}
	return order, nil
}

// RunReport is the public, path-free run report. It never contains a host
// path, a credential, or a compatibility verdict.
type RunReport struct {
	SchemaVersion string          `json:"schemaVersion"`
	RunID         string          `json:"runId"`
	Status        RunStatus       `json:"status"`
	Lease         *Lease          `json:"lease,omitempty"`
	Terminal      *TerminalRecord `json:"terminal,omitempty"`
	Error         *ReportError    `json:"error,omitempty"`
}

// NewRunReport projects a durable record into the public report shape.
func NewRunReport(r RunRecord) RunReport {
	return RunReport{
		SchemaVersion: RunReportSchemaVersion,
		RunID:         r.RunID,
		Status:        r.Status,
		Lease:         r.Lease,
		Terminal:      r.Terminal,
		Error:         r.Error,
	}
}

// RunListReport is the public, path-free listing of the durable run set. Like
// RunReport it never contains a host path, a credential, or a compatibility
// verdict.
type RunListReport struct {
	SchemaVersion string      `json:"schemaVersion"`
	Runs          []RunReport `json:"runs"`
}

// NewRunListReport projects durable records into the public list shape,
// preserving the caller's (sorted) order.
func NewRunListReport(reports []RunReport) RunListReport {
	return RunListReport{
		SchemaVersion: RunListSchemaVersion,
		Runs:          reports,
	}
}
