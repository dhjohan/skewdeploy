# ADR 0012 — Controlled execution and bounded evidence

## Status

Accepted (M4 Step B0). Defines how a hardened sandbox workload is
supervised to completion — compile, record, run, classify, evidence —
and the ADR-6 outcome precedence as an executable contract in
`internal/domain`. This ADR also records the deferral of the blocking
run-command CLI surface that ADR 0009 assigned to M4.

## Context

M3 built the policy layer: `sandbox.Compile` turns an untrusted spec
into a locked-down `oci.ContainerSpec`, and `Manager.RecordResource`
records resources in the ledger before they exist (ADR-9). What was
missing is the supervised middle: something must create the container,
watch it under a deadline, decide what its ending means, and hand
caller and later tiers a bounded record of what happened — without
ever turning an infrastructure accident into a workload result.

PLAN ADR-6 states the rule from the prototype: evidence is not
verdict, exit zero is not PASS, and one fixed precedence decides every
outcome. In this repository that precedence did not exist as code; M4
makes it a pure, exhaustively tested function before any real daemon
is involved.

## Decision

### Evidence contract (`internal/domain`)

- `ExecutionEvidence` (`skewdeploy.execution.v1`) is the record of one
  supervised command: schema version, run id, container name,
  digest-pinned image actually executed, outcome, observed exit code
  when any, start instant and duration from the injected clock, and an
  optional `Failure` (`domain.ReportError`) whose `Kind` carries the
  frozen OCI kind string verbatim where one exists (ADR-7) and whose
  `Message` is redacted and bounded to `MaxEventDetailLen` runes by the
  producer.
- **No command text is ever recorded.** Argv is the highest-risk field
  to persist: later tiers' workloads carry credentials there, and the
  text is untrusted (prompt-injection surface). The caller constructed
  the spec and already knows the argv; the record loses nothing it
  needs. A regression test plants credential- and verdict-shaped argv
  and asserts neither reaches the marshaled evidence.
- `Validate()` fails closed on shape and consistency: `COMPLETED`
  requires an observed zero exit, `NONZERO_EXIT` requires an observed
  non-zero exit, `INFRASTRUCTURE_ERROR` requires its failure attached,
  and every field respects the persisted bounds. A structural test pins
  that no field of the contract types names a verdict concept.

### Outcome precedence (ADR-6, executable)

`ResolveOutcome(OutcomeSignals)` is total and applies one order:

```text
heartbeat-lost > cancelled > timed-out > nonzero-exit >
infrastructure-error > completed
```

Two consequences are load-bearing. First, an observed non-zero exit
outranks an infrastructure failure recorded alongside it, while a zero
exit does not: infra beats completed, never the reverse. Second, the
zero-signal input (nothing observed, nothing failed) resolves to
`INFRASTRUCTURE_ERROR` — silence is not an observation of success.
Signals are re-sampled immediately before classification, so a lease
loss landing in the same instant as an observed exit is decided by
precedence, not by sampling luck; a consumed lease-loss value stays
latched for the rest of the call.

### Executor (`internal/execution`)

- `Execute(ctx, Request{RunID, Spec sandbox.Spec, Timeout})` compiles
  the spec through `sandbox.Compile` itself. There is no API that
  accepts a precompiled `oci.ContainerSpec`, so no caller can route
  around the sandbox policy minimum and still call the result
  controlled execution.
- Construction requires both a runtime and a `Recorder`
  (`NewExecutor` refuses nil for either). Recording is not optional:
  an unrecorded container is exactly the leak ADR-9 prevents.
- The ledger entry (`container:<name>`, depending on `network:<name>`
  when the compiled spec attaches to a bridge) is recorded before
  creation. The container name is therefore required — it is the
  stable identity the close verifier later inspects and removes by.
  A recorder failure aborts before any daemon contact.
- `Timeout` is required and positive, with no default, and starts
  after the record succeeds: it bounds create, start, and the wait.
  Deadline classification reads the injected clock, so tests advance
  time deterministically instead of sleeping; against the real clock
  it coincides with the context deadline the runtime calls carry.
- Polling inspects immediately after start, then waits on the
  injected poll gate (`PollInterval`, default 100 ms) between
  inspections. On timeout, cancellation, or lease loss the executor
  stops the container with a **detached** bounded context
  (`context.WithoutCancel` plus `StopGrace + 5s`; grace default 5 s):
  stopping on the already-ended caller context would be a no-op that
  leaves the workload running. One final bounded inspect captures an
  exit code when the runtime reports one. A stop failure is recorded
  in the evidence and never rewrites the outcome that triggered it.
- **The executor never removes.** Verified removal stays solely with
  `Manager.Close` and its runtime verifier — the one path with the
  record→verify→sweep discipline. The fake-runtime matrix asserts no
  `remove:` call ever reaches the runtime.
- **Return contract.** Failures before execution is attempted (nil
  context, invalid request, policy refusal, missing name, recorder
  failure) return a classified error and no evidence. Once execution
  is attempted, every ending — daemon failure included — returns
  evidence with a classified outcome and a nil error: infrastructure
  failure is data, and a caller must not be able to drop it by
  ignoring an error return.
- Layering: `execution → {domain, oci, sandbox, redact}`. It does not
  import `internal/run`: heartbeat and lease composition (wiring the
  lease-loss channel from `Manager.Run`'s classified errors) belongs
  to callers. Evidence is returned in memory only; persistence as
  `execution.json` arrives with the report surface in M6b.

### CLI surface deferral (amends ADR 0009)

ADR 0009 assigned the blocking run-command surface to M4. That
assignment is deferred to the harness milestone (M9): M6b, the first
consumer, uses the executor as a library per matrix cell, so a
command surface designed now would guess flags and lifecycle
orchestration for a consumer that does not exist. B1 proves the
programmatic wiring (heartbeat composition, lease-loss signaling,
close-verifier removal) end to end, which is precisely the path the
future command will call.

## Rejected alternatives

- **Accepting a precompiled `oci.ContainerSpec`.** Any valid-but-weaker
  spec could then be executed under the controlled-execution name.
  Compiling inside `Execute` keeps one locked shape.
- **An optional recorder (direct API use in tests/tools).** A nil
  recorder becomes the unrecorded-container backdoor the ledger
  exists to close. Tests inject a fake recorder instead.
- **Executor-side removal.** Two removal paths would drift: only
  `Run.Close` verifies. The executor stops; close proves gone.
- **Recording the command (bounded/redacted).** Redaction patterns are
  a mitigation, not a proof, for a field that later tiers fill with
  credentials — and the text is untrusted. Omission is the bound that
  cannot regress.
- **Persisting evidence now (`execution.json` artifact).** No consumer
  can read a new durable surface yet; the record shape is frozen in
  domain so M6b can persist it without a contract change.

## Consequences

- M6b cells supervise through this executor plus the heartbeat
  composition proven in B1; M5's DB service and M8's in-container app
  verification reuse the same outcome vocabulary and evidence shape.
- The OOMKilled flag stays untrusted (ADR 0010): an OOM kill surfaces
  as `NONZERO_EXIT` with the SIGKILL exit code, the stable observable.
- Adding an outcome or signal means extending `ResolveOutcome`, its
  pairwise precedence rows, and `ExecutionEvidence.Validate` together
  — the tables fail until all three agree.
