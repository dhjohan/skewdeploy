package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

// ExecutionSchemaVersion is the frozen evidence schema for controlled
// execution (M4, ADR 0012). It is versioned independently of the run
// record so a later tier can evolve execution evidence without a store
// schema migration.
const ExecutionSchemaVersion = "skewdeploy.execution.v1"

// MaxExecutionContainerNameLen bounds the container name carried by one
// execution evidence record. The name is also the runtime identity in
// the `container:<name>` ledger key, so the bound stays inside the
// ledger key bound (MaxLedgerKeyLen).
const MaxExecutionContainerNameLen = 128

// opExecutionValidate is the stable operation name used by classified
// execution-evidence validation failures.
const opExecutionValidate = "execution validate"

func newExecutionError(detail string) *RunError {
	return &RunError{Kind: ErrorKindInvalidRecord, Op: opExecutionValidate, Detail: detail}
}

// ExecutionOutcome is the classified result of one supervised command.
// It is evidence about what happened, never a compatibility conclusion:
// no outcome value asserts that a schema is compatible or incompatible
// with anything (ADR-6).
type ExecutionOutcome string

const (
	// ExecutionOutcomeHeartbeatLost means the run's lease was lost while
	// the command was under supervision. It outranks every other signal:
	// after a lease loss the executor no longer owns the outcome.
	ExecutionOutcomeHeartbeatLost ExecutionOutcome = "HEARTBEAT_LOST"
	// ExecutionOutcomeCancelled means the caller's context was cancelled.
	ExecutionOutcomeCancelled ExecutionOutcome = "CANCELLED"
	// ExecutionOutcomeTimedOut means the command's own deadline passed
	// before an exit was observed.
	ExecutionOutcomeTimedOut ExecutionOutcome = "TIMED_OUT"
	// ExecutionOutcomeNonzeroExit means the workload was observed to
	// exit with a non-zero code. It is a workload result, not a verdict:
	// an exit code says only that the process ended that way.
	ExecutionOutcomeNonzeroExit ExecutionOutcome = "NONZERO_EXIT"
	// ExecutionOutcomeInfrastructureError means supervision itself failed
	// (create, start, inspect, …) or ended without any observed exit.
	// It must never be read as a workload result.
	ExecutionOutcomeInfrastructureError ExecutionOutcome = "INFRASTRUCTURE_ERROR"
	// ExecutionOutcomeCompleted means the workload was observed to exit
	// with code zero. Exit zero is not PASS: it asserts only that this
	// one process ended successfully.
	ExecutionOutcomeCompleted ExecutionOutcome = "COMPLETED"
)

// IsValid reports whether o is one of the known execution outcomes. The
// empty outcome is invalid: an unclassified result must be visible as
// such, never rendered as a success-shaped zero value.
func (o ExecutionOutcome) IsValid() bool {
	switch o {
	case ExecutionOutcomeHeartbeatLost,
		ExecutionOutcomeCancelled,
		ExecutionOutcomeTimedOut,
		ExecutionOutcomeNonzeroExit,
		ExecutionOutcomeInfrastructureError,
		ExecutionOutcomeCompleted:
		return true
	default:
		return false
	}
}

// OutcomeSignals is the total input to ResolveOutcome: every signal a
// supervisor can observe about one command, sampled at classification
// time. ExitCode is nil when no exit was ever observed.
type OutcomeSignals struct {
	// LeaseLost reports that the run's lease was lost during execution.
	LeaseLost bool
	// Cancelled reports that the caller's context was cancelled.
	Cancelled bool
	// TimedOut reports that the command's deadline passed.
	TimedOut bool
	// InfrastructureFailed reports that a supervision operation
	// (create, start, inspect, …) failed.
	InfrastructureFailed bool
	// ExitCode is the observed exit code, or nil when never observed.
	ExitCode *int
}

// ResolveOutcome applies the ADR-6 precedence to one signal set:
//
//	heartbeat-lost > cancelled > timed-out > nonzero-exit >
//	infrastructure-error > completed
//
// The function is total and fails closed: a signal set with no observed
// exit and no failing signal still resolves to INFRASTRUCTURE_ERROR,
// because "nothing went wrong and nothing was observed" is not an
// observation of success. Infrastructure failure can therefore never
// be serialized as a workload result, let alone a success.
func ResolveOutcome(s OutcomeSignals) ExecutionOutcome {
	switch {
	case s.LeaseLost:
		return ExecutionOutcomeHeartbeatLost
	case s.Cancelled:
		return ExecutionOutcomeCancelled
	case s.TimedOut:
		return ExecutionOutcomeTimedOut
	case s.ExitCode != nil && *s.ExitCode != 0:
		return ExecutionOutcomeNonzeroExit
	case s.InfrastructureFailed:
		return ExecutionOutcomeInfrastructureError
	case s.ExitCode != nil:
		return ExecutionOutcomeCompleted
	default:
		return ExecutionOutcomeInfrastructureError
	}
}

// ExecutionEvidence is the bounded, redacted, no-verdict record of one
// supervised command (M4). It deliberately carries no command text: the
// caller constructed the spec and already knows the argv, while argv is
// the highest-risk field to persist (injected credentials travel there
// in later tiers, and the text is untrusted). Workload identity comes
// from fields the executor controls — container name, digest-pinned
// image, outcome, exit code. Failure carries the frozen OCI kind string
// as its Kind attribute where one exists (ADR-7), already redacted and
// bounded by the producer.
type ExecutionEvidence struct {
	SchemaVersion  string           `json:"schemaVersion"`
	RunID          string           `json:"runId"`
	ContainerName  string           `json:"containerName"`
	Image          string           `json:"image"`
	Outcome        ExecutionOutcome `json:"outcome"`
	ExitCode       *int             `json:"exitCode,omitempty"`
	StartedAt      time.Time        `json:"startedAt"`
	DurationMillis int64            `json:"durationMillis"`
	Failure        *ReportError     `json:"failure,omitempty"`
}

// Validate classifies one evidence record read back from a producer or
// a persisted document. A record that fails validation is treated as
// infrastructure failure, never as a usable result: the outcome/exit
// consistency rules below are what keep a COMPLETED claim checkable —
// it is only valid with an observed zero exit, an INFRASTRUCTURE_ERROR
// is only valid with its failure attached, and nothing may exceed the
// persisted bounds.
func (e ExecutionEvidence) Validate() error {
	if e.SchemaVersion != ExecutionSchemaVersion {
		return newExecutionError("unexpected execution schema version")
	}
	if _, err := NormalizeRunID(e.RunID); err != nil {
		return err
	}
	if strings.TrimSpace(e.ContainerName) == "" ||
		utf8.RuneCountInString(e.ContainerName) > MaxExecutionContainerNameLen {
		return newExecutionError("execution container name is missing or out of bounds")
	}
	for _, r := range e.ContainerName {
		if r < 0x20 || r == 0x7f {
			return newExecutionError("execution container name contains control characters")
		}
	}
	if !isPinnedImageReference(e.Image) {
		return newExecutionError("execution image must be a canonical digest-pinned reference (repository@sha256:<64 lowercase hex>)")
	}
	if !e.Outcome.IsValid() {
		return newExecutionError("unknown execution outcome")
	}
	if e.StartedAt.IsZero() {
		return newExecutionError("execution startedAt is required")
	}
	if e.DurationMillis < 0 {
		return newExecutionError("execution duration cannot be negative")
	}
	switch e.Outcome {
	case ExecutionOutcomeCompleted:
		if e.ExitCode == nil || *e.ExitCode != 0 {
			return newExecutionError("completed outcome requires an observed zero exit code")
		}
	case ExecutionOutcomeNonzeroExit:
		if e.ExitCode == nil || *e.ExitCode == 0 {
			return newExecutionError("nonzero-exit outcome requires an observed non-zero exit code")
		}
	case ExecutionOutcomeInfrastructureError:
		if e.Failure == nil {
			return newExecutionError("infrastructure-error outcome requires its failure to be attached")
		}
	case ExecutionOutcomeHeartbeatLost, ExecutionOutcomeCancelled, ExecutionOutcomeTimedOut:
		// These outcomes legitimately carry no exit code, and a stop
		// attempt after them may or may not capture one; neither shape
		// is a consistency violation.
	}
	if e.Failure != nil {
		if e.Failure.Kind == "" || e.Failure.Message == "" {
			return newExecutionError("execution failure kind and message are required")
		}
		if utf8.RuneCountInString(string(e.Failure.Kind)) > MaxLedgerKindLen ||
			utf8.RuneCountInString(e.Failure.Message) > MaxEventDetailLen {
			return newExecutionError("execution failure is out of bounds")
		}
	}
	return nil
}
