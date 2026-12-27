# Skewdeploy

Skewdeploy is the public engineering repository for **skewsim**: rollout safety for schema-changing pull requests.

The goal is to catch common database migration skew *before* rollout by combining a fast diff gate, lock-hazard probes, sandboxed PostgreSQL execution, and bounded, reproducible evidence.

## Planned capabilities

- Tiered analysis:
  - Tier 0: sub-50ms diff gate for schema-touching changes.
  - Tier 1: lock-hazard probes against a database clone.
  - Tier 2: 2×2 runtime matrix comparing previous/previous, previous/current, current/previous, and current/current application and database states.
- Zero-destructive Git capture for dirty working trees.
- One ephemeral PostgreSQL server per run with CoW-style template cloning.
- Sandboxed application execution with explicit trust boundaries and no Docker socket exposure.
- Correlation between SQLSTATE failures, exact DDL statements, and query sites.
- Structured Markdown remediation recipes for expand/contract migration changes.
- Stateless CLI, MCP task integration, agent hooks, and GitHub PR reporting.

## Current status

This repository contains the full engineering plan in [`PLAN.md`](./PLAN.md), guardrails in [`AGENTS.md`](./AGENTS.md), and a technical reference in [`ARCHITECTURE.md`](./ARCHITECTURE.md). The audit-remediation stack (#64-#71) and follow-ups #80/#81 (run-lock reclaim serialization; state-root containment) and #82/#83 (`.repomixignore` pack exclusions; per-store reclaim test hook) are merged.

M1's durable run-state foundation is in place: the pure contract layer (`internal/domain`, `internal/redact`) and the durable store primitives (`internal/runstore`) — lifecycle/leases, the event and resource ledgers, per-run locking, and a resource-aware shutdown that refuses to terminalize while any resource is unverified (ADR 0015). `internal/version` remains a minimal baseline package, not product functionality. M6a (ADR 0014, raw-SQL migration engine) is paused pending prioritization.

## Tier 0 diff gate (M0A)

```bash
go run ./cmd/skewdeploy gate --repo . --format json
```

The gate reads Git status without mutating the target repository and decides whether configured raw-SQL schema paths changed. It returns `RUN_REQUIRED`, `SKIPPED_NO_SCHEMA_TOUCH`, `ERROR`, or `CANCELLED`. These are execution statuses, not compatibility verdicts; the gate never emits `PASS`.

The contract is recorded in [`docs/adr/0001-tier0-diff-gate.md`](./docs/adr/0001-tier0-diff-gate.md).

## Isolated snapshot capture (M0B deliverable)

```bash
go run ./cmd/skewdeploy snapshot \
  --repo . \
  --base origin/main \
  --out /path/to/empty/snapshot-parent
```

This creates an isolated snapshot directory containing `manifest.json`, an isolated `objects/` and `index`, `wt-base/`, and `wt-head/`. It excludes credential-like paths, rejects symlinks/submodules/unsafe paths, bounds capture size, and never mutates the source repository. The report is path-free and contains no compatibility verdict. See [`docs/adr/0002-isolated-snapshot-capture.md`](./docs/adr/0002-isolated-snapshot-capture.md).

## Durable run state (M1, contract layer)

M1 adds the durable foundation for later execution tiers: a run lifecycle
state machine, a lease/heartbeat ownership model, an append-only event ledger,
a resource ledger, and a resource-aware run shutdown path beside the store
shutdown.

At this point the pure contract layer exists — `internal/domain/run.go`
(statuses, the closed transition table, lease and ledger contracts, run
reports) and `internal/redact` (fail-closed sanitization of untrusted text) —
along with the durable store primitives in `internal/runstore`: atomically
replaced `run.json` records, a bounded two-file append-only event ledger, and
per-run locking, all confined to an `os.Root` beneath the state root.

A run comes into existence exactly once, through `CreateRun`, and a duplicate
create is rejected rather than overwriting a live run. Events require a record:
appending to a run that does not exist fails with `RECORD_NOT_FOUND` and
creates nothing.

`Store.Close(ctx)` shuts the store down in one ordered path: new operations
are rejected with `STORE_CLOSED`, the operations already in flight are drained
within the caller's context, and only then is the state root closed. A close
that cannot drain in time fails classified and the store never re-opens, so a
shutdown can never cut a durable critical section in half. Per-run lock slots
are reclaimed when a run finishes, so a long-lived store's slot map is bounded
by concurrency rather than by the number of runs it ever touched.

A crash that tears the final ledger line no longer wedges the run.
`RepairLedger(ctx, runID, lease)` drops at most that one incomplete line,
validates the retained history with the same code the read path uses, and
commits atomically — so it is deterministic, idempotent, and leaves interior
corruption fatal. Reads never repair on their own, and the report carries the
last retained sequence as the caller's resume point.

Ownership is a lease in the run record, not the lock directory.
`AcquireLease` installs a new generation, `Heartbeat` renews it, and every
mutating path is fenced against it, so a process whose lease was reclaimed
gets `STALE_LEASE` instead of writing into a run it no longer owns. A stale
lock directory left by a crash is reclaimed by `AcquireLease` once the lease
lapses, and reads bypass it so a crashed run stays inspectable. All lease time
comes from the store's injected clock.

`internal/run` is the lifecycle manager over those primitives: `Create`,
`Start` (CREATED → RUNNING with a new lease generation), `Heartbeat`,
`Finish` (the terminal-only lifecycle write, which also releases the lease),
`Close` (resource-aware run shutdown), `CloseStore` (store shutdown),
`Reclaim` (crash recovery: new generation plus ledger repair in one critical
section), `Run` (the heartbeat loop that holds a live run's lease while the
caller does its work), `Reconcile` (writes the terminal `ERROR` record for a
run whose holder crashed — its lease has lapsed), and `Inspect` (record,
retained events, and a derived `NONE`/`ACTIVE`/`EXPIRED` lease state). Nothing
lifecycle-critical lives in memory — the durable record and ledger are the
state — so one manager per command invocation is enough.

`Close` requires a non-nil context so the caller can bound external cleanup,
validates the outcome, transition, lease, and dependency graph before its
first write, then verifies and removes resources in reverse dependency order
outside store locks, one durable critical section per resource. A verified
removal is durable; a failed verification is retained on the entry as a
bounded, redacted close error with a close-failed audit event, never dropped
and never presented as removal. Cancellation or a crash leaves resumable
progress: a retry skips already-removed entries without duplicating events.
Close terminalizes only when every resource is verified removed: if any
verification failed it returns a classified error naming the unverified keys
and writes **no** terminal record, so the run stays `RUNNING` and resumable
instead of leaving a leak behind a success-shaped outcome. Only after the
sweep does one final fenced transaction verify each resource entry against its
preflight identity and the allowed close outcome, reject the terminal write if
any entry was added, dropped, or left in a state the sweep cannot vouch for,
and record the terminal outcome. See
[`docs/adr/0015-close-refuses-unverified-resources.md`](./docs/adr/0015-close-refuses-unverified-resources.md).
`Finish` keeps its narrower audit sequence and does not run the sweep.

`Run` holds a live run's lease while the caller does its work: it renews once
immediately and then on `HeartbeatInterval` (a third of the lease TTL by
default), and it never returns nil on a lost lease. Every exit is a classified
error that names the reason the loop ended — the caller's cancellation or
deadline, a lapsed or fenced lease, a run another path terminalized, or a store
closed underneath it — so a caller that ignores the result cannot believe a run
is still owned when it is not. An interrupted loop leaves the durable lease
untouched, so `Reclaim` followed by `Run` resumes the run.
`Heartbeat` remains the single on-demand renewal.

`Reconcile` reclaims the lapsed lease (which also repairs a crash-torn ledger
tail) and writes terminal `ERROR` with `Reconciled: true` plus one
`RUN_RECONCILED` event. It refuses a run whose lease is still live — a caller
that merely read the record can present a lease that passes the generation
fence, so liveness is checked at the manager — and it never runs the resource
sweep: a crashed run's leftover resources stay visible as unremoved entries.
`Reconciled` in the report is true only for a reconciled run; `Finish` and
`Close` leave it false.

Every resource a run creates is recorded before it exists. `resources.json`
holds the bounded per-run resource set — one atomically replaced whole-set
document, because entries are updated in place when a resource is removed —
and `AddResource` writes the entry, then the caller creates the resource. A
process that dies in between leaves a leak the shutdown path can close, rather
than a resource nobody knows about. `RemoveResource` marks an entry removed
only after the caller proves the resource is gone: an unverified removal is
rejected, a verified removal records the time, the proof, and any close error
on the entry, and a retried removal after a crash is an idempotent no-op.
The set is fenced like every other write, terminal runs reject resource
changes outright, and a dependency must already exist in the set before a
resource that names it is added. The contracts are recorded in
[`docs/adr/0005-resource-ledger.md`](./docs/adr/0005-resource-ledger.md).

Two commands expose it, with JSON output and the state root defaulting to the
OS user cache directory (outside the target repository):

```text
skewdeploy run create    [--state-root DIR] RUN_ID
skewdeploy run inspect   [--state-root DIR] RUN_ID
skewdeploy run close     [--state-root DIR] --outcome OUTCOME [--reason TEXT] RUN_ID
skewdeploy run reconcile [--state-root DIR] [--reason TEXT] RUN_ID
skewdeploy run list      [--state-root DIR]
```

Output is one path-free JSON document on stdout, written only after the
durable transition committed; on failure stdout stays empty and the
classified error goes to stderr (exit 2, or 130 on cancellation). `close`
accepts `COMPLETED`, `FAILED`, or `CANCELLED` — `ERROR` is reserved for
`reconcile`. No run performs migration work or emits a compatibility
verdict yet.

The M2 runtime is in [`internal/oci`](./internal/oci): the `Runtime`
contract with a frozen 14-kind failure taxonomy, the Docker adapter over
the modular Moby client (`client v0.6.4` / `api v1.57.1`, Apache-2.0), the
double-resolution digest procedure (a moved tag is `DIGEST_MISMATCH`, a
missing platform `PLATFORM_MISMATCH`), container lifecycle with optional
image inspect, and named volumes. `run close` verifies ledger cleanup
through the runtime via `run.CloseVerifierForRuntime` — inspect, remove,
re-inspect — so a removal is only marked once the daemon proves the
object gone. A real-Docker integration suite (lifecycle, OOM kill,
image-not-found, double-resolution stability) runs in its own CI step on
Linux; elsewhere it skips with a written reason. Contracts are recorded
in [`docs/adr/0003-durable-run-state.md`](./docs/adr/0003-durable-run-state.md), [`docs/adr/0004-runstore-durability.md`](./docs/adr/0004-runstore-durability.md), [`docs/adr/0005-resource-ledger.md`](./docs/adr/0005-resource-ledger.md), [`docs/adr/0006-run-shutdown-path.md`](./docs/adr/0006-run-shutdown-path.md), and [`docs/adr/0007-heartbeat-loop.md`](./docs/adr/0007-heartbeat-loop.md), [`docs/adr/0008-crash-reconciliation.md`](./docs/adr/0008-crash-reconciliation.md), [`docs/adr/0009-run-cli-surface.md`](./docs/adr/0009-run-cli-surface.md), [`docs/adr/0010-oci-runtime-contract.md`](./docs/adr/0010-oci-runtime-contract.md), and [`docs/adr/0015-close-refuses-unverified-resources.md`](./docs/adr/0015-close-refuses-unverified-resources.md).

The M3 hardened sandbox is in [`internal/sandbox`](./internal/sandbox):
`Compile` is the only path from a policy `Spec` to a runnable container
— digest-pinned image, unprivileged numeric UID, mandatory resource
bounds, read-only rootfs, dropped capabilities, and no network by
default. Workloads that need a peer get a per-run internal bridge with
no egress route, created and removed through the runtime and verified
by the close sweep; `Manager.RecordResource` puts every resource in the
ledger before it is created. A real-Docker escape suite proves no
egress, peer-only traffic, no daemon socket, read-only rootfs, and
unprivileged UID by in-container exit codes, and the compile-time
invariants are mutation-tested. The contract is recorded in
[`docs/adr/0011-hardened-sandbox.md`](./docs/adr/0011-hardened-sandbox.md).

The M4 controlled execution is in
[`internal/execution`](./internal/execution): `Execute` compiles the
hardened spec through the sandbox policy, records the ledger entry
before the container exists, supervises the workload under a required
bounded timeout, and returns an evidence record — observed exit code,
bounded redacted failure, never command text — classified by the ADR-6
outcome precedence (`ResolveOutcome`) as an executable contract.
Infrastructure failure is data: once execution is attempted, every
ending returns evidence with a classified outcome and never a verdict,
and silence resolves to `INFRASTRUCTURE_ERROR`, never success. The
executor stops the workload on a detached bounded context but never
removes; verified removal stays with the run-close sweep. The contract,
composition proofs, and real-Docker gate are recorded in
[`docs/adr/0012-controlled-execution.md`](./docs/adr/0012-controlled-execution.md).

The M5 per-run PostgreSQL service is in
[`internal/database`](./internal/database): one PostgreSQL container on a
per-run internal bridge, resolved from a digest-pinned image, with a bounded
tmpfs for `PGDATA`, no published ports, and readiness proven by SQL rather
than process state alone. It creates `db_migrator` and DML-only
`app_runtime`, keeps the bootstrap superuser unexposed, returns only the two
scoped DSNs in memory, and never persists or renders credentials. Every
created resource is recorded before it exists and is removed only through the
verified run-close path; startup failures stop a started container without
deleting it.

The real-Docker gate on Linux CI proves the identity model end to end: the
migrator can apply schema, `app_runtime` can read and write compatible
objects but cannot perform DDL or connect to the maintenance database, and a
verified close removes both the network and container. M5 does not yet apply
migrations or compare schemas; those are M6a and later. The contract and
as-built evidence are recorded in
[`docs/adr/0013-per-run-postgres-service.md`](./docs/adr/0013-per-run-postgres-service.md).

## Roadmap summary

| Milestone | Outcome |
|---|---|
| M0 | Baseline contracts, CI skeleton, protected main |
| M1 | Durable run state, ledger, lease/heartbeat, shutdown path |
| M2 | OCI runtime and container lifecycle |
| M3 | Hardened sandbox and internal networking |
| M4 | Controlled execution and bounded evidence |
| M5 | Per-run PostgreSQL service and roles |
| M6 | Migration engine and runtime matrix |
| M7 | Lock-hazard probe and skew verdict engine |
| M8 | Stack adapters and dependency caching |
| M9 | CLI/hooks/MCP/GitHub harness |
| M10 | Deterministic golden corpus and fault-injection release gate |

## Universal verification

The Tier 0 diff gate is live, but every milestone's gate is verified the
same way: the full canonical matrix from [`AGENTS.md`](./AGENTS.md) (format,
vet, full tests, repeated-count suites, shuffle, strict lint, Linux
cross-builds, govulncheck, gitleaks) green on the checked-in state, race
tests and real-Docker integration on Linux CI, plus one falsification
case for every new invariant. Milestones close only when their gate
passes; PR bodies paste the exact observed output.

See [`PLAN.md`](./PLAN.md) for the complete milestone gates and implementation details.

## Verification and security

Run the canonical verification and security commands from [`AGENTS.md`](./AGENTS.md) before opening a pull request.

Secret scanning runs locally through `.githooks/pre-commit` and in CI against both the working tree and complete Git history. Report security findings privately as documented in [`SECURITY.md`](./SECURITY.md).

When packing this repository for AI tools, Repomix applies `.gitignore` and `.repomixignore` on top of its built-in defaults. `.repomixignore` is the pack-specific exclusion list: environment files, keys, certificates, local databases, customer data, lockfiles, build output, generated files, and large static assets. Keep it in sync with `.gitignore` whenever either one changes.

## License

This repository is licensed under the Apache License, Version 2.0.

You may obtain a copy of the License at:

```text
http://www.apache.org/licenses/LICENSE-2.0
```

See [`LICENSE`](./LICENSE) for the full license text.

Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.