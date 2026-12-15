// Package execution is the controlled-execution layer (ADR 0012): it
// supervises one hardened workload command at a time — compile a
// sandbox policy spec, record the container in the run ledger before
// creating it, run it under a caller-chosen deadline, classify the
// outcome by the ADR-6 precedence, and return bounded no-verdict
// evidence.
//
// The executor owns no durable state and no lifecycle rules: recording
// goes through the injected Recorder (production: run.Manager's
// RecordResource) and verified removal stays with the run close path.
// It never removes a container itself.
package execution

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/redact"
	"github.com/dhjohan/skewdeploy/internal/sandbox"
)

// Stable operation names for classified execution failures.
const (
	opExecutionNew     = "execution new"
	opExecutionExecute = "execution execute"
)

// DefaultPollInterval is the default rhythm at which a running
// container is inspected.
const DefaultPollInterval = 100 * time.Millisecond

// DefaultStopGrace is the default grace period handed to the runtime
// when a supervised container must be stopped.
const DefaultStopGrace = 5 * time.Second

// cleanupSlack bounds the detached contexts used to stop a container
// and take a final look at its state after the caller's context has
// already ended (timeout, cancellation, lease loss). It is an
// internal constant, not a public knob: cleanup must always be able
// to run, and its bound must not be configurable away.
const cleanupSlack = 5 * time.Second

// resourceKindContainer is the ledger kind the close verifier owns for
// containers; keys are "container:<name>".
const resourceKindContainer = "container"

// Recorder records one ledger resource before it exists. It is the
// Manager.RecordResource seam: production wiring passes that method,
// tests pass a recording fake. A Recorder failure aborts execution
// before any daemon contact.
type Recorder func(ctx context.Context, runID string, res domain.LedgerResource) error

// PollGate waits between container inspections. It blocks until the
// next inspection is due and returns the context's error when the
// caller ends the wait. Nil installs the real ticker at PollInterval.
// Tests inject a gate that drives state transitions or signals
// deterministically — no test sleeps.
type PollGate func(ctx context.Context) error

// Options configures an Executor.
type Options struct {
	// Now is the executor's clock, used for the ledger entry time and
	// the evidence span. Nil means time.Now; tests inject a manually
	// advanced clock, which also drives deadline classification.
	Now func() time.Time
	// PollInterval is the inspection rhythm. Zero means
	// DefaultPollInterval; negative is refused.
	PollInterval time.Duration
	// StopGrace is the grace period passed to the runtime Stop call
	// when a supervised container must be stopped. Zero means
	// DefaultStopGrace; negative is refused.
	StopGrace time.Duration
	// LeaseLost, when non-nil, is watched for a single error value
	// meaning "the run's lease was lost". The first non-nil value
	// consumed wins for the rest of that Execute call. The channel is
	// per-executor: supervise one run per Executor, or accept that a
	// consumed loss is not replayed to a later call.
	LeaseLost <-chan error
	// Wait is the poll gate. Nil means a real timer at PollInterval.
	Wait PollGate
}

// Executor supervises hardened workload commands against a runtime.
type Executor struct {
	rt           oci.Runtime
	record       Recorder
	now          func() time.Time
	pollInterval time.Duration
	stopGrace    time.Duration
	leaseLost    <-chan error
	wait         PollGate
}

// NewExecutor returns an Executor over rt and record. Both are
// mandatory: there is no execution path that skips the ledger, because
// an unrecorded container is exactly the leak ADR-9 exists to prevent.
func NewExecutor(rt oci.Runtime, record Recorder, opts Options) (*Executor, error) {
	if rt == nil {
		return nil, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opExecutionNew,
			Detail: "a container runtime is required",
		}
	}
	if record == nil {
		return nil, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opExecutionNew,
			Detail: "a ledger recorder is required",
		}
	}
	pollInterval := opts.PollInterval
	if pollInterval < 0 {
		return nil, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opExecutionNew,
			Detail: "poll interval cannot be negative",
		}
	}
	if pollInterval == 0 {
		pollInterval = DefaultPollInterval
	}
	stopGrace := opts.StopGrace
	if stopGrace < 0 {
		return nil, &domain.RunError{
			Kind:   domain.ErrorKindInvalidRecord,
			Op:     opExecutionNew,
			Detail: "stop grace cannot be negative",
		}
	}
	if stopGrace == 0 {
		stopGrace = DefaultStopGrace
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
	return &Executor{
		rt:           rt,
		record:       record,
		now:          now,
		pollInterval: pollInterval,
		stopGrace:    stopGrace,
		leaseLost:    opts.LeaseLost,
		wait:         wait,
	}, nil
}

// Request is one supervised command. Spec is the untrusted policy
// description; the executor compiles it through the sandbox policy
// layer itself, so no caller can supply a less-hardened container
// shape. Timeout is required (positive): there is no default, because
// an unsupervised-duration command is a hang, and different callers
// legitimately budget very different durations.
type Request struct {
	RunID string
	Spec  sandbox.Spec
	// Timeout bounds create, start, and the wait for exit. It starts
	// after the ledger record succeeds, so a slow record cannot eat
	// the workload's budget.
	Timeout time.Duration
}

func invalidRequest(detail string) *domain.RunError {
	return &domain.RunError{Kind: domain.ErrorKindInvalidRecord, Op: opExecutionExecute, Detail: detail}
}

// Execute supervises one command and returns its evidence.
//
// Return contract, pinned by ADR 0012:
//
//   - Failures before execution is attempted — nil context, invalid
//     run id or timeout, a spec the sandbox policy refuses, a missing
//     container name, or a failed ledger record — return a classified
//     error and no evidence. Nothing reached the daemon.
//   - Once execution is attempted, every outcome returns evidence with
//     a classified ExecutionOutcome and a nil error, including daemon
//     failures, nonzero exits, timeouts, cancellation, and lease
//     loss. Infrastructure failure is data the caller must not be able
//     to drop by ignoring an error return.
//
// The container is recorded in the ledger (key "container:<name>",
// depending on the run's network when the spec attaches to one)
// before it is created, and is never removed by the executor: on
// timeout, cancellation, or lease loss the executor stops it with a
// detached bounded context and leaves verified removal to the run
// close path. The evidence never contains the command text.
func (e *Executor) Execute(ctx context.Context, req Request) (domain.ExecutionEvidence, error) {
	if ctx == nil {
		return domain.ExecutionEvidence{}, invalidRequest("context is required")
	}
	runID, err := domain.NormalizeRunID(req.RunID)
	if err != nil {
		return domain.ExecutionEvidence{}, err
	}
	if req.Timeout <= 0 {
		return domain.ExecutionEvidence{}, invalidRequest("execution timeout must be positive")
	}
	name := req.Spec.Name
	if strings.TrimSpace(name) == "" {
		return domain.ExecutionEvidence{}, invalidRequest("execution container name is required")
	}
	compiled, err := sandbox.Compile(req.Spec)
	if err != nil {
		return domain.ExecutionEvidence{}, err
	}

	// Record-before-create (ADR-9): the ledger entry is durable before
	// the container exists, under "container:<name>" — the identity
	// the close verifier will inspect and remove by afterwards.
	res := domain.LedgerResource{
		Key:       resourceKindContainer + ":" + name,
		Kind:      resourceKindContainer,
		CreatedAt: e.now().UTC(),
	}
	if compiled.Network == oci.NetworkBridge {
		res.DependsOn = []string{"network:" + compiled.NetworkAttachment}
	}
	if err := domain.ValidateNewLedgerResource(res); err != nil {
		return domain.ExecutionEvidence{}, err
	}
	if err := e.record(ctx, runID, res); err != nil {
		return domain.ExecutionEvidence{}, err
	}

	startedAt := e.now().UTC()
	execCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	var (
		exitCode       *int
		infraFailed    bool
		primaryFailure *domain.ReportError
		containerID    string
		needStop       bool
		leaseLostSeen  bool
	)

	// sample folds the live signals — lease channel, execution
	// context, and the injected clock against the request deadline —
	// into one OutcomeSignals value. The clock check makes deadline
	// classification deterministic under an injected clock; in
	// production it coincides with the context deadline the runtime
	// calls carry. A lease loss, once consumed, stays latched for the
	// rest of the call: the channel value is spent the moment it is
	// read, and classification must still see it at the end.
	sample := func(code *int, infra bool) domain.OutcomeSignals {
		if e.drainLeaseLost() {
			leaseLostSeen = true
		}
		signals := domain.OutcomeSignals{
			LeaseLost:            leaseLostSeen,
			InfrastructureFailed: infra,
			ExitCode:             code,
		}
		if err := execCtx.Err(); err != nil {
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				signals.TimedOut = true
			case errors.Is(err, context.Canceled):
				signals.Cancelled = true
			}
		}
		if e.now().Sub(startedAt) >= req.Timeout {
			signals.TimedOut = true
		}
		return signals
	}

	// finish samples the signals one last time and builds the
	// evidence. Sampling here — after the outcome is otherwise known —
	// is what closes the race where a lease loss lands in the same
	// instant the exit is observed: precedence, not timing luck,
	// decides.
	finish := func() (domain.ExecutionEvidence, error) {
		if needStop && containerID != "" {
			captured, stopFailure := e.stopAndCapture(execCtx, containerID, exitCode)
			if exitCode == nil {
				exitCode = captured
			}
			if primaryFailure == nil {
				primaryFailure = stopFailure
			}
		}
		signals := sample(exitCode, infraFailed)
		outcome := domain.ResolveOutcome(signals)
		if outcome == domain.ExecutionOutcomeInfrastructureError && primaryFailure == nil {
			primaryFailure = &domain.ReportError{
				Kind:    domain.ErrorKindCommandFailed,
				Message: "execution ended without an observed exit",
			}
		}
		finishedAt := e.now().UTC()
		durationMillis := finishedAt.Sub(startedAt).Milliseconds()
		if durationMillis < 0 {
			durationMillis = 0
		}
		evidence := domain.ExecutionEvidence{
			SchemaVersion:  domain.ExecutionSchemaVersion,
			RunID:          runID,
			ContainerName:  name,
			Image:          compiled.Image,
			Outcome:        outcome,
			ExitCode:       exitCode,
			StartedAt:      startedAt,
			DurationMillis: durationMillis,
			Failure:        primaryFailure,
		}
		if err := evidence.Validate(); err != nil {
			return domain.ExecutionEvidence{}, err
		}
		return evidence, nil
	}

	created, err := e.rt.Create(execCtx, compiled)
	if err != nil {
		infraFailed = true
		primaryFailure = failureFrom(err)
		return finish()
	}
	containerID = created.ID
	if strings.TrimSpace(containerID) == "" {
		infraFailed = true
		primaryFailure = failureFrom(errors.New("runtime returned a container without an id"))
		return finish()
	}

	if err := e.rt.Start(execCtx, containerID); err != nil {
		infraFailed = true
		primaryFailure = failureFrom(err)
		return finish()
	}

	// Poll: inspect immediately after start, then wait on the gate
	// between inspections. Lease, cancellation, and deadline signals
	// are re-sampled at the top of every iteration after the first, so
	// a signal delivered by the gate is classified on the next pass
	// rather than after another wait.
	first := true
	for {
		if !first {
			signals := sample(nil, false)
			if signals.LeaseLost || signals.Cancelled || signals.TimedOut {
				needStop = true
				break
			}
		}
		first = false

		state, err := e.rt.Inspect(execCtx, containerID)
		if err != nil {
			infraFailed = true
			primaryFailure = failureFrom(err)
			needStop = true
			break
		}
		if state.Exited {
			code := state.ExitCode
			exitCode = &code
			break
		}
		if err := e.wait(execCtx); err != nil {
			if e.drainLeaseLost() {
				leaseLostSeen = true
			}
			if execCtx.Err() == nil && !leaseLostSeen {
				// The wait itself failed for a reason that is
				// neither the caller's context nor a lease loss:
				// supervision broke, which is infrastructure
				// failure, and the container may still be running.
				infraFailed = true
				primaryFailure = failureFrom(err)
			}
			needStop = true
			break
		}
	}

	return finish()
}

// drainLeaseLost consumes at most one value from the lease-loss
// channel: a non-nil error means the lease was lost.
func (e *Executor) drainLeaseLost() bool {
	if e.leaseLost == nil {
		return false
	}
	select {
	case err := <-e.leaseLost:
		return err != nil
	default:
		return false
	}
}

// stopAndCapture stops the container on a detached bounded context —
// the caller's context has already ended by the time this runs on the
// timeout/cancel/lease paths, and stopping on it would be a no-op —
// then takes one final bounded look at the state to capture an exit
// code when the runtime reports one. A stop failure is returned for
// the evidence; the outcome classification is unaffected.
func (e *Executor) stopAndCapture(ctx context.Context, id string, exitCode *int) (*int, *domain.ReportError) {
	var failure *domain.ReportError
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), e.stopGrace+cleanupSlack)
	if err := e.rt.Stop(stopCtx, id, e.stopGrace); err != nil {
		failure = failureFrom(err)
	}
	stopCancel()

	inspectCtx, inspectCancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupSlack)
	defer inspectCancel()
	if state, err := e.rt.Inspect(inspectCtx, id); err == nil && state.Exited {
		code := state.ExitCode
		return &code, failure
	}
	return exitCode, failure
}

// failureFrom renders one supervision failure as bounded evidence. The
// frozen OCI kind is carried verbatim as the Kind attribute (ADR-7);
// an unclassified cause collapses to COMMAND_FAILED with its redacted
// text preserved in the message.
func failureFrom(err error) *domain.ReportError {
	if err == nil {
		return nil
	}
	kind := string(oci.KindOf(err))
	if kind == "" {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			kind = string(oci.FailureKindTimeout)
		case errors.Is(err, context.Canceled):
			kind = string(oci.FailureKindCancelled)
		default:
			kind = string(domain.ErrorKindCommandFailed)
		}
	}
	message := redact.RedactBound(err.Error(), domain.MaxEventDetailLen)
	if message == "" {
		message = "execution operation failed"
	}
	return &domain.ReportError{Kind: domain.ErrorKind(kind), Message: message}
}
