# ADR 0012 — Controlled execution and bounded evidence

## Status

Accepted (M4 Steps B0–B1). Defines how a hardened sandbox workload is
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
  injected poll gate (default 100 ms, fixed rather than a public
  option) between inspections. On timeout, cancellation, or lease loss
  the executor stops the container with a **detached** bounded context
  (`context.WithoutCancel` plus a fixed 5 s stop grace + 5 s cleanup
  slack): stopping on the already-ended caller context would be a
  no-op that leaves the workload running. One final bounded inspect
  captures an exit code when the runtime reports one. A stop failure
  is recorded in the evidence and never rewrites the outcome that
  triggered it.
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

## As-built: supervised wiring and real-Docker proof (Step B1)

B1 proves the caller-side composition B0 deliberately left to callers,
without widening production layering or freezing a library API before a
real consumer exists.

### Lease-loss gate (test-local)

`Manager.Run` stops for many classified reasons: caller cancellation,
deadline, store shutdown, terminalization, a lapsed lease, or a lease
reclaimed by another holder. Only the last two are ownership loss.

B1 keeps the gate in its composition fixture as a test-local predicate:
`LEASE_EXPIRED` or `STALE_LEASE` on either a `*domain.RunError` or a
`*runstore.Error`, wrapped or direct, is lease loss; everything else,
including nil, `LEASE_NOT_OWNED`, `CANCELLED`, and unclassified errors,
is not. Message text is never inspected. The predicate is not exported
until the first production caller (M6b) needs it; that caller promotes
it with the same classification table.

The distinction is load-bearing: `HEARTBEAT_LOST` outranks `CANCELLED`
in the ADR-6 precedence, so forwarding every loop exit would turn an
ordinary caller cancellation into ownership loss.

### Composition proofs (`internal/run` external tests)

Three deterministic tests drive the real `Manager`, the existing
heartbeat handshake, and the ordinary `oci.FakeRuntime`, which now
resolves container names as the daemon does:

- healthy execution: one renewal, `COMPLETED`/0 with no lease-loss
  value forwarded, loop cancellation and join, then `Close` with
  `CloseVerifierForRuntime` emits one verified removal and the
  container is gone;
- reclaimed lease: a second holder reclaims generation 2 while the
  executor is parked in its poll gate; the loop exits `STALE_LEASE`,
  the gate forwards it, and the executor stops the still-running
  container and returns `HEARTBEAT_LOST` without removing it; the
  secondary holder's `Close` then verifies removal;
- caller cancellation: the loop exits `CANCELLED`, nothing is
  forwarded, and the executor still stops the workload on its detached
  context and returns `CANCELLED`, never `HEARTBEAT_LOST`.

All waits are handshake- or channel-driven; no test sleeps.

### Real-Docker gate (`internal/execution` integration test)

One run and one image resolution supervise three hardened commands
sequentially: `sh -c "exit 0"` → `COMPLETED`/0, `sh -c "exit 17"` →
`NONZERO_EXIT`/17, and `sleep 30` under a 2 s timeout → `TIMED_OUT`
with one post-stop inspection confirming the container exited. The
timeout row asserts only stable observables; daemon signal propagation
and `OOMKilled` are not asserted. A single `Manager.Close` with
`CloseVerifierForRuntime` then proves every container absent and
records exactly three verified removals, zero close failures, and one
close-finished event. The close outcome is supplied explicitly by the
test; it is never inferred from execution evidence.

### Layering and CI

Production `execution` still imports only `{domain, oci, sandbox,
redact}` and never `run`. The arch guard has a separate test-only
allowance table — `internal/run` tests may compose `execution` and
`sandbox`; `internal/execution` tests may drive `run` — applied only
to `*_test.go` files, so a production import of `run` from `execution`
still fails `TestLayeringDirection`. CI's dedicated integration step
includes `./internal/execution`.

B1 adds no CLI command, no durable `execution.json`, no exported
composition API, and no supervisor framework; the composition is
caller-side code proven by tests, and the future caller composes the
same pieces.

## As-built: canonical image pin in evidence (audit remediation Step 5)

`ExecutionEvidence.Validate` checked its `Image` field with the same loose
`strings.Contains(image, "@sha256:")` substring test. Because `domain` may
not import `oci` (its import allowlist is stdlib-only plus the registered
vocabulary), the canonical rule is re-implemented stdlib-only in
`internal/domain/image.go` as a strict subset of the OCI grammar, and
`Validate` now enforces it. A record whose image is `name:tag@digest`, a
malformed or non-lowercase digest, or a non-normalized repository is
refused, so persisted evidence can never carry an image the runtime would
not have accepted. The mutation and parity tables in `execution_test.go`
pin the accepted and refused shapes.
