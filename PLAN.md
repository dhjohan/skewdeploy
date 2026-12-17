# skewsim — Final Engineering Plan (v4: product architecture × prototype scars)

## How to read this
Sections 1–2 are architecture. Section 3 is the milestone roadmap with gates. Section 4 is the execution detail per step (the merge point: your step design + the exact as-built mechanics). Sections 5–7 are failure modes, security, and harness. Section 8 is the golden corpus. Section 9 is the engineering protocol that makes the rest repeatable. Anything marked **[built]** was already proven in the prototype; those lessons are pre-decided, not options.

## 1. Architectural judgment — locked ADRs

**ADR-1 — Go orchestrator, single static binary.** Supervisor in Go, distributed as one static binary with thin wrappers (npx/uvx/Homebrew). Rationale stands: no runtime collision with the target repo's Node/Python inside worktrees; first-class Docker SDK; deterministic `context.WithTimeout`; sub-50ms startup for the pre-check gate. As-built specifics: Go 1.27.x; Docker behind the modular Moby client (`github.com/moby/moby/client` + `…/moby/api`) — never the `+incompatible` monorepo, which drags test/OTel deps into the graph; pure-Go `pgx/v5` stdlib for DB access; `CGO_ENABLED=0` static Linux amd64/arm64 builds in CI. Process-group signaling (`Setpgid`) applies to the git child processes the supervisor spawns; container work goes through the runtime abstraction.

**ADR-2 — Tiered pipeline; the gate never emits PASS.** Tier 0 diff gate (<50ms, `SKIPPED_NO_SCHEMA_TOUCH`); Tier 1 lock-hazard probe; Tier 2 full 2×2 runtime matrix. Static-only SQL diffing is not a verdict (it misses ORM hydration, defaults, enums); always-on containers waste ~45s on CSS edits. **[built]** Tier 0 exists and is proven: it produces `RUN_REQUIRED` or skip — never `PASS`.

**ADR-3 — One ephemeral DB server per run + CoW template cloning.** One Postgres container per run; seed N-1 once into `db_seed_stage`; clone per cell (`CREATE DATABASE … TEMPLATE`) in ~50–150ms instead of booting/seeding 4 servers. Reconciliation with the prototype: the per-run database service already exists **[built]** — the delta is *inside* it: add the `db_migrator`/`app_runtime` role split, seed + freeze + template, and per-cell clones. Storage is the bounded tmpfs PGDATA **[built]**, sized for the server plus N clones (document the memory math; fsync/synchronous_commit/full_page_writes off because durability is irrelevant for a disposable server). The frozen OCI contract rejects writable mounts, so template cloning is the *server-side* way to get cheap cells without any writable volume.

**ADR-4 — Stateless core, async MCP tasks.** The core engine is a stateless CLI taking (run ID, work directory); MCP is a thin Task server per the 2026-07-28 stateless spec (`tasks/get`, `tasks/cancel`, `_meta` OTel context). A 20–90s matrix must never block a synchronous tool call or depend on session state.

**ADR-5 — Verdict vocabulary is a compatibility surface.** Two layers, both stable: report status (`PASS/FAIL/INCONCLUSIVE/SKIPPED/ERROR/CANCELLED`) and the skew verdict enum (`PASS`, `FAIL_FORWARD_SKEW`, `FAIL_BACKWARD_SKEW`, `FAIL_LOCK_HAZARD`, `INCONCLUSIVE_BROKEN_BASE`). Report schema changes are versioned; a new verdict value is an ADR-level decision. **[built]** report schema v1 with statuses exists; the skew verdict is the M7 addition.

**ADR-6 — Evidence is not verdict; exit zero is not PASS.** Every execution layer returns classified outcomes and bounded evidence and never a conclusion. **[built]** the outcome precedence (heartbeat-lost > cancelled > timed-out > nonzero-exit > infrastructure-error > completed), the no-verdict-field records, and the falsification tests that prove infrastructure failure can't read as a workload result.

**ADR-7 — Per-package failure taxonomies; the OCI kind set is frozen.** `oci.FailureKind` is a compatibility surface; every other package owns its vocabulary and carries the OCI kind as an attribute where one exists. **[built]** `internal/oci`, `internal/database.DatabaseFailure`, `internal/migrations.MigrationFailure` follow this; adding an OCI kind requires an ADR.

**ADR-8 — Trust boundaries are explicit and asymmetric.** Untrusted code (N-1 and HEAD, possibly LLM-authored) runs only in hardened sandboxes with no Docker socket, no host credentials, no egress beyond the DB peer, bounded resources. Trusted services (Postgres) run under their own narrower policy. **[built]** both layers exist with mutation-tested escape invariants.

**ADR-9 — Durable ledger + verified run shutdown.** Every created resource is recorded under a stable key before creation and removed in dependency order after verified removal; `Run.Close(ctx, terminal, reason)` owns resource verification, ordering, and terminal persistence, while heartbeat shutdown and automatic reconciliation remain later phases. **[resource close built; Phase 3 hooks open]**.

**ADR-10 — Git protocol: protected main, squash, runbook merge.** 1 code-owner review, strict required check, admins enforced, linear history, no force pushes; administrative merges follow the capture → relax-review-only → merge → restore → verify runbook. **[built]** and executed repeatedly.

## 2. System topology (annotated with as-built packages)

```
[Claude Code hook / Codex / dsh / GitHub Action / CLI / MCP Task server]
        │  (all thin; the core is a stateless CLI taking run-id + workdir)
        ▼
┌─ internal/config + domain ─ config discovery, rollout policy, cell vocabulary ─┐
│ 0. Diff Gate & ORM auto-detect      <50ms → SKIPPED_NO_SCHEMA_TOUCH            │
└──────────────────┬─────────────────────────────────────────────────────────────┘
                   ▼
┌─ internal/source ── zero-destructive snapshot (temp index; never stash/checkout)┐
│ 1. GIT_INDEX_FILE dirty-tree capture; wt-base @ merge-base; wt-head @ dirty SHA│
└──────────────────┬─────────────────────────────────────────────────────────────┘
                   ▼
┌─ internal/database (+ migrations + template cloning) ── ONE server per run ────┐
│ 2. seed N-1 once as db_migrator → freeze → db_template_base                    │
│         ├─ 3A Tier 1: lock-hazard probe on a clone (pg_locks / relfilenode)    │
│         └─ 3B Tier 2: 2×2 matrix on per-cell template clones, app_runtime DML  │
└──────────────────┬─────────────────────────────────────────────────────────────┘
                   ▼
┌─ internal/execution + sandbox + matrix ── per-cell supervised commands, evidence┐
│ 4. Verdict engine: SQLSTATE ↔ DDL ↔ query site; expand/contract recipes       │
└───────────────────────────────────────────────────────────────────────────────┘
        │  bounded, redacted, no-verdict-in-evidence JSON
        ▼
   report (versioned) + execution.json + per-cell evidence + ledger + lease
```

## 3. Milestone roadmap with gates (from scratch)

Each milestone ends green on the full verification matrix (§9) before the next starts. "Gate" is the merge criterion, not the task list.

| # | Milestone | Scope | Gate |
|---|---|---|---|
| M0 | Baseline + contract freeze | CI skeleton, module pins, contracts written down, branch protection on day one, `AGENTS.md`-style operating doc | CI green on an empty-but-gating repo; contracts reviewed |
| M1 | Durable run state | store, record + state machine, ledger, lease/heartbeat, `Run.Close`, artifacts | crash-reconcile, path-escape, transition, and `-race` heartbeat tests |
| M2 | OCI runtime | `Runtime` + Docker adapter, readiness, frozen failure kinds, digest+platform verification | fake suite + real Docker lifecycle/OOM/not-found tests — **gate closed** (PRs #29–#33, ADR 0010) |
| M3 | Hardened sandbox | `SandboxSpec` compile, policy validation, per-run internal network, ledger discipline | mutation-tested escape invariants — **gate closed** (PRs #35–#38, ADR 0011) |
| M4 | Controlled execution | supervised command, outcome precedence, bounded evidence, no-verdict records | fake-runtime outcome/cleanup matrix + real Docker hardened command — **gate closed** (PRs #41–#46, ADR 0012) |
| M5 | DB service | per-run Postgres, roles, tmpfs PGDATA, digest pin, readiness, cleanup | real Docker: identity, hardening, no ports, credentials isolated — **gate closed** (PRs #48–#54, ADR 0013) |
| M6a | Migration engine | SQL discovery/order/apply, lexer, tracking table, drift | splitter unit suite + real Docker apply/re-apply/drift/rollback |
| M6b | Matrix runner | server-admin surface (roles, freeze, template, clones) in `internal/database`; cells from policy; per-cell evidence; verdict synthesis; fault-injection gate | no fault (Docker down, pull fail, DB fail, migration fail, timeout, cancel, evidence loss, missing cell) can emit PASS; peak-clone memory profile holds inside the spec bound |
| M7 | Tier 1 lock probe + verdict engine | lock_timeout probe, `pg_locks` polling, relfilenode rewrite detection, SQLSTATE↔DDL↔site correlation, expand/contract recipes | golden-corpus lock cases fail as `FAIL_LOCK_HAZARD`, safe-expand passes; ADR 0015 records measured clone sizes and the final memory bound |
| M8 | Stack adapters + dep caching | raw-SQL (existing engine), Prisma/Drizzle/Alembic/Goose detection + non-interactive apply + schema-drift parity; lockfile-hashed reflink/hardlink dependency store, read-only mounts | per-adapter golden cases incl. forgotten-migration drift |
| M9 | Harness | stateless CLI wiring, Claude Code/Codex hooks (Tier 0 silent, Tier 1/2 on schema touch), MCP Task server, GitHub Action PR comment | hook latency budget; MCP task lifecycle; action on a fixture PR |
| M10 | Golden corpus | the 10 synthetic repos below, run in CI on every merge | all 10 deterministic, none flaky across `-count=5` + race |

Everything through M6a is **[built]** in the prototype; M6b onward is the remaining work. A from-scratch team gets there faster by taking the scars in §4–§6 as pre-decisions.

### M1 as-built (this repository)

The skewdeploy rebuild of M1 proceeds as store primitives first, then the run
manager that consumes them. Landed: contract layer (`internal/domain/run.go`,
`internal/redact`); durable store in `internal/runstore` — atomic records,
bounded two-file ledger, transactional `Mutate`, per-run locking; the
record-first invariant, under which `CreateRun` is the only entry point that
creates durable run state; and the single store shutdown path —
`Store.Close(ctx)` rejects new work with `STORE_CLOSED`, drains in-flight
operations within the given context, then closes the root, while reclaiming
per-run lock slots so a long-lived store's map is bounded by concurrency rather
than by runs touched;
and the deterministic, idempotent `RepairLedger`, which recovers a crash-torn
ledger tail by dropping at most one incomplete final line and validating the
retained history with the same code the read path uses; and the lease layer —
`AcquireLease`, `Heartbeat`, and generation-fenced writes on every mutating
path, with stale-lock reclamation gated on the durable lease and reads that
stay inspectable after a crash.

Landed in `internal/run`: the lifecycle manager — `Create`, `Start`,
`Heartbeat`, `Finish` (the terminal-only lifecycle operation, which releases
the lease), resource-aware `Close`, store-only `CloseStore`, `Reclaim` (new
generation plus ledger repair in one critical section), and `Inspect` with a
derived lease state — behind the `skewdeploy run create` and `inspect`
commands. `Close` validates the outcome, transition, lease, and dependency
graph before its first write, sweeps resources in reverse-dependency order
outside store locks, verifies through `Options.CloseVerifier` (nil is the M1
verified seam), records failed closes as bounded redacted `CloseError` values
plus `LEDGER_RESOURCE_CLOSE_FAILED` events, resumes cleanly after cancellation
or a crash, and then validates the durable set per entry in the final
transaction — every swept entry in the exactly allowed state it produced,
every untouched entry identical to its preflight snapshot, no key added or
dropped — before recording `RUN_CLOSE_FINISHED`, the status change, and the
terminal record. `Close` requires a non-nil context so the caller can bound
external cleanup. `Finish` keeps its audit sequence and shares only the
terminal record write. `Run` is the heartbeat loop: it holds a live run's lease
by renewing once immediately and then on a third of the lease TTL (or an
`Options.HeartbeatInterval` below the TTL), renews through the existing fenced
`Heartbeat` store path, and stops with a classified error that names the reason
— the caller's cancellation or deadline, a lapsed or reclaimed lease, a
terminalized run, or a closed store. It never returns nil on a lost lease, so a
caller cannot mistake a run it no longer owns for one it still holds, and an
interrupted loop leaves the durable lease untouched so `Reclaim` plus `Run`
resumes it (see `docs/adr/0007-heartbeat-loop.md`). `Reconcile` is the crash
reconciliation path: it refuses a live lease at the manager (`LEASE_NOT_OWNED`,
because a caller that merely read the record presents a lease that passes the
generation fence), reclaims the lapsed lease — which repairs a torn ledger
tail in the same critical section — then appends `RUN_RECONCILED` and
`RUN_STATUS_CHANGED` before writing terminal `ERROR` with `Reconciled: true`
through the shared `finishLocked`, which is now parameterized with a
`reconciled` flag that `Finish` and `Close` leave false. It never runs the
resource sweep (see `docs/adr/0008-crash-reconciliation.md`). Landed in
`internal/runstore`: the resource ledger — a
bounded, atomically replaced `resources.json` set per run (see
`docs/adr/0005-resource-ledger.md` and `docs/adr/0006-run-shutdown-path.md`),
with `AddResource` recording an entry under a stable key before the resource
exists, `RemoveResource` marking a removal only after verified cleanup and
idempotently afterwards, and `LEDGER_RESOURCE_ADDED`/`REMOVED` audit events
appended in the same fenced critical section as the write.

The `run close`/`reconcile`/`list` commands landed (Phase 4, ADR 0009):
path-free JSON on stdout only after the durable transition committed, empty
stdout on failure, `ERROR` reserved for reconcile at the CLI, and the state
root confined outside the working-directory repository. The
command-boundary path-escape tests landed with them (PR #27), closing M1's
gate: crash-reconcile, path-escape, transition, and `-race` heartbeat tests
are all in. The ledger-tail repair and the lease work are fault findings
on the store primitives, not new product behaviour.

The M2 OCI runtime landed (`internal/oci`, ADR 0010; PRs #29–#33): the
`Runtime` contract with a frozen 14-kind taxonomy and fake, the Docker
adapter over the modular Moby client (`client v0.6.4` / `api v1.57.1`,
Apache-2.0) with the double-resolution digest procedure, error funnel,
container lifecycle, status mapping, and volumes; real close verifiers
`run.CloseVerifierForRuntime` wired into `run close`; and a real-Docker
integration suite gated on daemon availability (lifecycle, OOM kill,
image-not-found, double-resolution stability) running in its own CI step
while the general unit step skips it. M2's gate is closed: the fake suite
plus real-Docker lifecycle/OOM/not-found tests all pass on Linux CI.
Two daemon behaviours worth remembering: Docker Hub surfaces a missing
repository as a daemon 500 carrying registry auth text, not a clean
404/401 — absence classification on distribution reads handles all
three shapes; and the OOMKilled flag is not reliably propagated, so the
OOM test asserts the SIGKILL exit code (137) and logs the flag.

The M3 hardened sandbox landed (`internal/sandbox`, ADR 0011; PRs
#35–#38): `Spec.Validate` and `Compile` are the only path from an
untrusted workload description to a runnable `oci.ContainerSpec` —
digest-pinned image, non-root numeric UID, mandatory memory/CPU/PIDs
bounds, read-only rootfs, cap-drop ALL, no-new-privileges, no binds, no
daemon socket, never privileged, and network `none` unless the spec
names the run's internal bridge (zero values are safe readings, never
daemon defaults). The Docker adapter carries the hardening fields
explicitly and refuses malformed ones before any daemon contact.
Per-run internal bridges (`NetworkOptions{Internal}`) are created,
inspected, and removed through the runtime, and the close verifier owns
the `network:` ledger kind alongside `container:` and `volume:`;
`Manager.RecordResource` is the record-before-create entry point —
lease-fenced, terminal-refusing, dependency-enforcing — so every
resource is in the ledger before it exists. M3's gate is closed: the
compile-time escape invariants are mutation-tested (every policy rule
has a refusal row that fails if the rule is deleted), and a real-Docker
escape suite proves no egress by default, peer-only traffic on the
internal bridge, no daemon socket inside the workload, read-only
rootfs, and unprivileged UID — each by an in-container exit code, since
the runtime has no log surface — on Linux CI.

The M4 controlled execution landed (`internal/execution`, ADR 0012; PRs
#41–#46): the evidence contract (`domain.ExecutionEvidence`,
`skewdeploy.execution.v1`) records one supervised command with its
observed exit code, bounded redacted failure, and no command text;
`ResolveOutcome` makes the ADR-6 precedence — heartbeat-lost >
cancelled > timed-out > nonzero-exit > infrastructure-error >
completed — a total function, so zero signal resolves to
`INFRASTRUCTURE_ERROR` and an infrastructure accident can never be read
as a workload result. `Execute` compiles the spec through
`sandbox.Compile` itself, requires a recorder (the ledger entry is
written before creation), requires a positive timeout, polls through an
injected gate, stops the workload on a detached bounded context, and
never removes — verified removal stays with `Manager.Close`. Step B1
proved the caller-side composition: the heartbeat handshake, a
test-local lease-loss gate, three deterministic composition proofs, and
one real-Docker gate supervising hardened commands through
`COMPLETED`/0, `NONZERO_EXIT`/17, and `TIMED_OUT`, then proving verified
removal through a single `Manager.Close`. The M4 gate is closed: the
fake-runtime outcome/cleanup matrix and the real-Docker hardened
command pass on Linux CI. The follow-up work removed unused B1
scaffolding (#43), fixed the source-level path truncation that could
hide a migration behind unrelated paths (#44), consolidated the two Git
process executors into one (#45), and deleted unused convenience
surfaces (#46). The blocking run-command CLI surface stays deferred to
M9 per ADR 0012.

The M5 per-run PostgreSQL service landed (`internal/database`, ADR 0013;
PRs #48–#54): the OCI contract was extended for a trusted database service,
then the service itself gained the per-run internal bridge, digest-pinned
image resolution, bounded tmpfs PGDATA, the `db_migrator`/`app_runtime`
identity split, digest-pinned platform validation, real SQL readiness,
credential generation and isolation, verified privilege boundaries, and
record-before-create ledger entries. Failure paths stop a started container
without ever removing it; `Manager.Close` owns verified removal. M5's gate
is closed on Linux CI: the merged-tree real-Docker suite proved identity,
privilege denial, maintenance-database lockout, post-start default
privileges, no published ports, and verified close, and the full post-merge
CI run was green. The first real-image contact exposed one test-only
assertion defect (the resolved reference is the pure `name@digest` form);
the posture itself needed no change. Two falsification probes proved the
gate fails when the maintenance lockout or default table grants are removed
and were reverted after observation. Migration application remains M6a;
no compatibility verdict exists yet.

The defects found while building the store are now guarded mechanically, not
just fixed: `internal/arch` enforces the process boundary, the M1 layering,
no-sleep and justified-skip test rules, no panics in product code, and the
injected store clock, all by parsing real sources with `go/ast`. The store's
own invariants have one canonical test each — every mutating method is fenced,
every operation retires its admission exactly once, and every failure is a
classified error labelled with the caller's operation — so a new public method
that breaks one of those contracts fails a named test.

### M1 Phase 2 — resource-aware `Manager.Close` (merged)

**Status: merged as PR #20.** This phase makes run shutdown consume the durable resource ledger
without changing the store schema, adding dependencies, or expanding into later
phases.

#### Objective and boundaries

`Manager.Close` must:

- validate the requested terminal outcome and transition before writing;
- adopt and fence the run's durable lease, refusing an expired one;
- close resources in deterministic reverse-dependency order;
- skip entries whose verified removal is already durable;
- verify outside store locks, with one durable critical section per resource;
- retain redacted, bounded close failures without marking those entries removed;
- share terminal persistence and lease release with `Finish`;
- remain resumable after cancellation or a crash partway through the sweep;
- reject event appends to terminal runs on both store append paths.

Non-goals: the heartbeat loop and automatic reconciliation (Phase 3), the
`run close`/`list`/`reconcile` commands (Phase 4), real OCI/process cleanup (M2),
multi-coordinator mutual exclusion, new dependencies, schema versions, CI jobs,
or durable file formats. The one-coordinator fencing threat model remains as
documented; this phase must not silently redesign it.

#### 1. Resolve the manager API collision

The existing `Manager.Close(ctx)` only drains and closes the store. Rename that
passthrough to:

```go
func (m *Manager) CloseStore(ctx context.Context) error
```

Then add the run-shutdown API:

```go
func (m *Manager) Close(
    ctx context.Context,
    runID string,
    outcome domain.RunOutcome,
    reason string,
) (domain.RunRecord, error)
```

Update the existing passthrough's call sites in `internal/cli/run.go` and
`internal/run/manager_test.go`. Keep `runstore.Store.Close(ctx)` unchanged. Do
not add a CLI close command in this phase.

The documentation must distinguish three operations:

- `Manager.Close`: resource-aware run shutdown;
- `Manager.CloseStore`: store admission shutdown, drain, and root release;
- `Manager.Finish`: terminal-only lifecycle operation using the same shared
  terminal-write helper, without synthesizing close-lifecycle events.

#### 2. Add pure deterministic resource ordering

In `internal/domain/run.go`, add:

```go
func LedgerCloseOrder(set []LedgerResource) ([]string, error)
```

Contract:

1. Call `ValidateLedgerResourceSet` first, preserving its classified failures
   for malformed entries, duplicates, dangling dependencies, and bound overflow.
2. Interpret `DependsOn` as a creation dependency: if `c` depends on `b` and `b`
   depends on `a`, close in the order `c, b, a`.
3. Use deterministic Kahn topological sorting. Track unresolved dependency
   counts, index dependents by dependency, and select ready keys
   lexicographically. Map iteration must never affect the audit order.
4. Include already-removed entries in graph construction and cycle detection;
   the manager, not this function, skips their cleanup.
5. On a cycle, return `INVALID_RECORD` and no usable order. Empty and singleton
   sets return their corresponding empty or one-key order.
6. Keep the function pure: no I/O, clock, store import, or process execution.
   The 64-resource bound makes a simple sorted-ready-slice implementation
   preferable to unnecessary optimization.

Add only the new event constant below and register it in `RunEventType.IsValid`:

```go
RunEventResourceCloseFailed RunEventType = "LEDGER_RESOURCE_CLOSE_FAILED"
```

Reuse the existing `RunEventCloseStarted` and `RunEventCloseFinished` constants;
leave `RunEventReconciled` unused until Phase 3.

Domain tests must cover empty, singleton, chain, diamond, independent-key
tie-breaking, permuted inputs, cycles, dangling dependencies, already-removed
entries in the graph, new-event validity, and continued rejection of unknown
event types. Permutations must produce byte-for-byte identical key orders.

Checkpoint:

```bash
gofmt -l ./internal/domain
go test ./internal/domain -count=1
go test ./internal/arch -count=1
```

#### 3. Reject terminal event appends on both store paths

In `internal/runstore/events.go`, add an internal helper equivalent to:

```go
func (s *Store) assertEventAppendable(
    id string,
    lease *domain.Lease,
    op string,
) error
```

It must read the durable record under the caller's operation label, reject a
terminal status with `TERMINAL_IMMUTABLE`, and otherwise apply
`fencedWriteGuard(rec.Lease, lease, s.now(), op)`.

The terminal check precedes fencing deliberately: a terminal record has no
lease, so nil-on-nil fencing alone would incorrectly permit an append. An old
non-nil lease on a terminal run is also terminal-immutable, not merely stale.

Wire the helper into both:

- `appendLocked`, replacing its separate record read and fence;
- `RunTx.AppendEvent`, replacing its stat-only record assertion, durable-lease
  read, and fence.

Both callers already hold the per-run lock. Do not reacquire it. Preserve the
caller's operation label on composed resource/lease writes and preserve the
transaction's cached contiguous event sequencing.

Add dedicated tests proving:

1. public `AppendEvent` after terminal returns a classified
   `TERMINAL_IMMUTABLE` labelled `runstore append-event`, including the former
   nil-on-nil lease hole, and leaves the event ledger unchanged;
2. `tx.AppendEvent` after terminal has the same behavior;
3. a terminal `tx.WriteRecord` followed by `tx.AppendEvent` in the same
   transaction rejects the append;
4. legitimate pre-terminal appends, including multiple transaction appends and
   `Finish`'s final status event, still succeed contiguously.

Update the terminal-append expectation in
`TestReleaseLeaseOnStartedRunPointsAtTerminalWrite` from `STALE_LEASE` to
`TERMINAL_IMMUTABLE`; non-terminal released-lease cases remain `STALE_LEASE`.
No new public store method is introduced, so the canonical registration tables
need no new rows. Their existing cases must remain green, while the dedicated
terminal tests falsify these specific paths.

Checkpoint:

```bash
go test ./internal/runstore -count=1
go test ./internal/runstore -count=5
go test ./internal/arch -count=1
```

#### 4. Extract one shared terminal-write helper

Before implementing `Close`, extract an internal helper in
`internal/run/manager.go`:

```go
func (m *Manager) finishLocked(
    tx *runstore.RunTx,
    current domain.RunRecord,
    outcome domain.RunOutcome,
    reason string,
) (domain.RunRecord, error)
```

Its only responsibility is the terminal record mutation and `tx.WriteRecord`:
set status and terminal outcome, set `FinishedAt` and `UpdatedAt` from the
injected clock, clear the lease, preserve `Reconciled == false`, write, and
return the record.

Callers retain responsibility for reading the current record, validating the
transition, obtaining ledger state, and appending events. This lets `Close`
insert `RUN_CLOSE_FINISHED` before the status event while `Finish` retains its
exact existing sequence:

```text
RUN_STATUS_CHANGED -> terminal run.json write -> lease released
```

Pin that sequence with a regression test, including reason redaction and lease
release. `Finish` must not delegate to the event-producing `Close`.

#### 5. Implement `Manager.Close` as preflight, sweep, and final transaction

Add to `run.Options` and retain on `Manager`:

```go
CloseVerifier func(context.Context, domain.LedgerResource) error
```

The verifier must not return success until actual resource removal has been
verified. Nil means verified only for the current M1 seam; M2 will install real
resource-specific verifiers. Verifier code always runs outside store locks.

Use explicit bounds when sanitizing untrusted text:

```go
reason = redact.RedactBound(reason, domain.MaxTerminalReasonLen)
closeMessage = redact.RedactBound(err.Error(), domain.MaxEventDetailLen)
```

##### A. Read-only preflight

Read the durable record, then reject everything possible before the first
write:

1. Require `outcome.IsValid()` so an unknown outcome cannot fall through
   `RunOutcome.Status()` as `ERROR`.
2. Call `ValidateRunTransition(rec.Status, outcome.Status())`. This rejects
   `CREATED` closes, gives `TERMINAL_IMMUTABLE` for terminal sources, and gives
   `INVALID_TRANSITION` for cases such as `CANCELLING -> COMPLETED`.
3. If the durable lease is expired at the manager's injected time, return
   `LEASE_EXPIRED` with no event, verifier call, removal, or terminal write.
   Recovery is `Reclaim` followed by `Close`.
4. Read `resources.json` and call `LedgerCloseOrder`. An invalid set or cycle
   fails before any write, including before `RUN_CLOSE_STARTED`.

The store's fences remain authoritative because the lease can expire or change
after this preflight.

##### B. Append `RUN_CLOSE_STARTED`

In one `Store.Mutate` using `rec.Lease`:

1. re-read the record through `tx.ReadRecord`;
2. revalidate the transition to close the preflight/write race;
3. obtain `tx.LedgerState`;
4. append `RUN_CLOSE_STARTED` at `LastSeq+1`.

Use validated fields such as the outcome for detail, not the untrusted reason.
If this transaction fails, return without invoking the verifier.

##### C. Sweep resources outside the lock

Iterate the precomputed key order and look up each preflight resource by key.

- If `RemovedAt != nil`, skip the entry: no verifier call and no duplicate
  removal event.
- Check the context between resources so cancellation stops further external
  work promptly.
- Call `CloseVerifier`, or treat a nil verifier as success.

On verified success, call the existing public `RemoveResource` with
`rec.Lease`, `m.now().UTC()`, `verified=true`, and nil close error. This keeps
one fenced critical section per resource and preserves verified-removal and
idempotency behavior.

On verifier failure, record the failure in its own `Mutate` and then continue
with siblings:

1. re-read the set with `tx.ReadResources`, avoiding a stale whole-set
   overwrite;
2. locate the entry by key;
3. leave `RemovedAt == nil` and `VerifiedRemoved == false`;
4. set a bounded, redacted `CloseError`;
5. write with `tx.WriteResources`;
6. append `LEDGER_RESOURCE_CLOSE_FAILED` in the same critical section.

The close-failed event contains validated/classified fields such as resource
key and error kind, not the raw verifier message. The redacted message remains
on the ledger entry. Error-kind mapping is deterministic: preserve
`*runstore.Error.Kind` and `*domain.RunError.Kind`, map context failures to
`CANCELLED`/`TIMEOUT`, and otherwise use `COMMAND_FAILED`.

Cancellation or deadline expiry stops the sweep rather than invoking more
verifiers. Propagate the context failure or the store's classified cancellation
error and do not write a terminal record. A store failure while recording
either success or failure also aborts; never write a terminal outcome with
incomplete evidence.

##### D. Final critical section

After the sweep, use one final `Store.Mutate` with the adopted lease:

1. re-read `current`;
2. revalidate `current.Status -> outcome.Status()` before appending anything;
3. read transaction ledger state;
4. append `RUN_CLOSE_FINISHED`;
5. append `RUN_STATUS_CHANGED`;
6. call `finishLocked` to persist the terminal record and release the lease;
7. return the terminal record only after the final transaction succeeds.

The durable sequence is:

```text
RUN_CLOSE_STARTED
LEDGER_RESOURCE_REMOVED and/or LEDGER_RESOURCE_CLOSE_FAILED
RUN_CLOSE_FINISHED
RUN_STATUS_CHANGED
terminal run.json write, lease cleared
```

`RUN_CLOSE_FINISHED` means the sweep and its evidence persistence finished; it
does not assert that every resource was removed. Verification failures do not
overwrite the caller-supplied run outcome. After all outcomes and the terminal
record are durably written, return the terminal record; unverified resources
remain visible through unremoved entries, `CloseError`, and close-failed events.

Keep the implementation split into small unexported helpers for close-started,
close-failure persistence, close-error classification, and terminal
finalization. Do not add manager-owned filesystem access or a second terminal
write implementation.

#### 6. Add the manager falsification suite

Extend `internal/run/manager_test.go` using the manually advanced injected
clock. Seed resources through `runstore`'s public API rather than adding
test-only product methods to `Manager`. Close any additional store in cleanup
and retain the documented Windows `TempDir` removal guard.

Required cases:

1. **Zero resources:** exact close-started, close-finished, status-change
   sequence; terminal outcome and reason; nil lease; `Reconciled == false`.
2. **Chain:** verifier and removal order exactly `c, b, a`; every entry verified
   removed with no close error; terminal inspection works.
3. **Diamond and ties:** verifier order equals `LedgerCloseOrder` across
   permuted insertion orders.
4. **Already removed:** no verifier call and no duplicate removal event.
5. **`Finish` unchanged:** no close events and the original status/terminal
   ordering remains.
6. **One verifier failure:** entry remains unremoved and unverified; bounded
   redacted `CloseError`; one close-failed event; siblings close; terminal
   record still lands and releases the lease.
7. **Multiple failures:** every failure is recorded independently and no failed
   entry is marked removed.
8. **Failing dependency:** dependents close first and the failure remains
   durable without dropping either entry's state.
9. **Cycle:** `INVALID_RECORD`, zero verifier calls and removals, no
   close-started event, record still `RUNNING` with its lease.
10. **Invalid requests:** close from `CREATED`, `CANCELLING -> COMPLETED`, and
    an invalid outcome are all rejected before events.
11. **Cancellation terminal:** `CANCELLING -> CANCELLED` succeeds with matching
    status and outcome.
12. **Lapsed lease:** at the exact expiry boundary return `LEASE_EXPIRED` with
    no writes or verifier calls; then reclaim and close successfully using the
    new generation.
13. **Double close:** the second call returns `TERMINAL_IMMUTABLE` with no more
    events or verifier calls.
14. **Concurrent closes:** synchronize through verifier channels; exactly one
    terminal winner, one classified loser, and one final status transition. Do
    not overassert one close-started event when both calls passed preflight.
15. **Stale generation during sweep:** pause a verifier, expire and reclaim from
    another manager, then release it; the old close is fenced and cannot write
    terminal state, while the reclaimed manager can resume.
16. **Reason redaction:** controls, credential-shaped text, and oversized input
    do not survive unchanged; the reason obeys `MaxTerminalReasonLen`.
17. **Close-error redaction:** secret-shaped text, controls, and long tails do
    not survive in `resources.json` or events; the message obeys
    `MaxEventDetailLen`.
18. **Cancellation mid-sweep:** early removals stay durable, no close-finished
    or terminal record appears, and a live retry skips removed entries and
    completes the rest.
19. **Failure recording close evidence:** cancellation or store failure at that
    boundary aborts without a terminal record.
20. **Store shutdown separation:** `CloseStore` still drains and closes the
    store without requiring a run ID or writing a run outcome; existing CLI
    create/inspect tests stay green.

Every channel wait that expects a hook must also select on the operation's
result channel so a broken fixture fails immediately instead of hanging. No
sleeps, wall-clock expiry, or unjustified skips.

#### 7. Update governed documentation with the implementation

Add `docs/adr/0006-run-shutdown-path.md` recording:

- `Close` versus `CloseStore` and the shared `finishLocked` decision;
- unchanged `Finish` audit behavior;
- outcome/transition/lease/dependency preflight and final revalidation;
- deterministic ordering and inclusion of removed entries in cycle detection;
- verification outside locks and one critical section per resource;
- partial durable progress, resumability, and close-failed audit evidence;
- terminal event rejection on both append paths;
- caller outcome versus cleanup evidence and `Reconciled == false` on close.

Rejected alternatives must include `Finish` delegating to `Close`, one
sweep-wide `Mutate`, verification under the lock, ordering in `runstore`,
pruning removed entries before cycle validation, dropping failed resources,
auto-reclaim during close, and multi-coordinator redesign in M1.

Update `README.md` to replace "`Finish` (the one shutdown path)" with the new
operation distinctions, explain verified resource close and retained close
errors, and link ADR 0006. Keep its command list limited to create/inspect.

Update this file's M1 as-built section when merged: disambiguate store close
from run close, mark resource-aware `Manager.Close` landed, remove it from
"Still open", and leave heartbeat, reconciliation, and remaining CLI commands
open. Do not claim the full M1 gate is complete after this phase.

No changes are expected to `AGENTS.md` (no new repository rule or public store
method), `.github/workflows/ci.yml` (existing jobs already cover these
packages), `go.mod`, or `go.sum`.

#### 8. Falsify the new invariants

Use temporary targeted edits and confirm each probe actually changed the file:

| Probe | Required failing test |
|---|---|
| Remove deterministic ready-key ordering | Diamond/tie/permutation tests |
| Remove cycle detection | Domain and manager cycle tests |
| Move cycle planning after close-started | Cycle zero-write test |
| Remove terminal check only from `appendLocked` | Public terminal-append test |
| Remove terminal check only from `RunTx.AppendEvent` | Transaction terminal-append tests |
| Mark failed verification as removed | Close-failure ledger tests |
| Omit the close-failed event | Audit-sequence test |
| Skip close-error redaction | Secret/control/bounding test |
| Remove final transition revalidation | Concurrent/transition race test |
| Allow close after lease expiry | Lapsed-lease zero-write test |
| Stop skipping removed entries | Retry/no-duplicate-event test |
| Route `Finish` through close events | Finish-sequence regression test |

Revert probes with targeted edits, never by discarding files containing real
work, then rerun the affected tests to prove restoration. After every scripted
or bulk edit immediately run:

```bash
go build ./...
go vet ./...
git diff --numstat
```

Review numstat for unexpectedly dropped declarations.

#### 9. Run the complete verification matrix

From the repository root:

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
go test ./internal/domain ./internal/source ./internal/diffgate ./internal/cli ./internal/snapshot ./internal/redact ./internal/runstore -count=5
go test ./internal/arch ./internal/run -count=5
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run --timeout 10m
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

Static cross-builds:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
```

Security and whitespace checks:

```bash
go run github.com/zricethezav/gitleaks/v8@v8.30.1 dir --no-banner --verbose --redact --exit-code 1 --config .gitleaks.toml .
go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --no-banner --verbose --redact --exit-code 1 --config .gitleaks.toml .
git diff --check
```

`gofmt -l .` must be silent. Run `go test ./... -race -count=1` in Linux CI; do
not claim it ran locally on the Windows machine without a C compiler.

#### 10. Branch, PR, merge, and handoff

1. Confirm a clean tree, configure `git config core.hooksPath .githooks`, and
   create `feat/m1-run-close`.
2. Use focused commits: domain ordering, terminal event guard, shared
   finalization refactor, resource-aware close, and documentation.
3. Stage named files only after reviewing `git status` and the diff; review
   `git diff --cached`. Keep the local `HANDOFF.md` ignored and uncommitted.
4. Open PR `feat(run): single shutdown path with verified resource close`.
   Include the API rename, exact event order, cleanup-failure semantics,
   resumability, threat-model limit, falsification evidence, and exact observed
   verification results including the local race-test limitation.
5. Require every PR check, including Linux `-race`, then squash-merge without
   force-push or bypassed hooks.
6. Fast-forward local `main`, delete the feature branch, verify post-merge CI
   and secret scanning, confirm a clean tree, and refresh local `HANDOFF.md`
   with the merge commit and Phase 3 as the next step.

#### Acceptance criteria

Phase 2 is accepted only when:

- illegal close requests and cyclic ledgers write no close-started event;
- verifier order is deterministic across input permutations;
- verification never runs under a store lock;
- only verified removals receive `RemovedAt` and `VerifiedRemoved`;
- every retained close failure is redacted, bounded, and auditable;
- partial progress can be retried without duplicate removal events;
- expired leases require `Reclaim`;
- `Finish` retains its audit sequence and shares only terminal finalization;
- normal close leaves `Reconciled == false`;
- both event append paths reject terminal runs with `TERMINAL_IMMUTABLE`;
- absent or failed verification is never presented as successful removal;
- all local and CI checks pass without new dependencies or CI exceptions;
- documentation distinguishes run shutdown from store shutdown and does not
  claim Phases 3–4 are complete.

## 4. Execution detail (your steps, hardened by as-built mechanics)

### Step 1 — Zero-destructive dirty-tree materialization
- Copy `.git/index` to a temp `GIT_INDEX_FILE`, `git add -A` against it only (honors `.gitignore`), `git write-tree` → synthetic dirty SHA. Never `checkout`/`stash`/`reset`/`worktree`/`update-ref` against the caller's repo (races editors, watchers, parallel agents).
- `wt-base`: `git worktree add --detach` at `merge-base origin/main HEAD`. `wt-head`: extract the dirty SHA via `git archive | tar -x` — avoids worktree lock-file pollution if the user already has worktrees open.
- Credential exclusion at capture time: `.env*`, `*.pem`, `*.key`, credential paths never enter `wt-head` **[built**: the source layer excludes tracked credential files and classifies unsupported repo features (submodules) as infrastructure errors, never skew]**.
- Dependency caching: compare lockfile hashes (`package-lock.json`, `pnpm-lock.yaml`, `uv.lock`, `go.sum`, `Cargo.lock`) between wt-base/wt-head; on match, serve a **shared read-only** dependency store (reflink/hardlink or read-only mount) into the sandbox; full install only on lockfile change. Bounds: the store mount is read-only, size-bounded, and labeled like every other resource. **[built**: the sandbox mounts sources/caches read-only by policy; the adapter layer is M8]**.

### Step 2 — Stack adapter interface + non-interactive drivers
```go
type StackAdapter interface {
    Detect(repoDir string) (Confidence, error)
    ListSchemaPaths() []string
    ApplyMigrations(ctx, repoDir, migratorDSN) (*MigrationResult, error)
    SeedBaseline(ctx, repoDir, dsn) error
    RunVerification(ctx, repoDir, runtimeDSN, mode VerifyMode) (*TestReport, error)
}
```
- Non-interactive always: `CI=true`, stdin `/dev/null`, so `prisma migrate dev`-style prompts fail fast rather than hanging.
- Version-aware CLI shifts (Prisma ≤7 vs 8 command moves; `drizzle-kit migrate` vs generate).
- Capture exact executed DDL: server-side `log_statement='ddl'` during apply — the ground truth for the verdict engine regardless of which ORM emitted it.
- **[built]** `internal/migrations` is the shared apply engine for SQL-emitting adapters: flat `.sql` discovery with numeric versions, a real lexer (dollar-quoted bodies, comments, strings — never naive `;` splitting), one transaction per file, transaction-control keyword rejection, a tracking table giving idempotent re-apply and **drift** detection, and context-first classification so timeout/cancellation are inconclusive rather than results.
- Pre-matrix drift parity (`drizzle-kit check` / `prisma migrate diff`) catches forgotten generated migrations before any cell runs.

### Step 3 — Realistic baseline seeding + template freeze
- One server per run, ephemeral tuning (`fsync=off`, `synchronous_commit=off`, `full_page_writes=off`).
- Roles: `db_migrator` owns DDL; `app_runtime` is DML-only (no DDL, no `COPY ... FROM PROGRAM`). This is what makes the self-migrating-test-suite trap safe: hidden `ALTER/DROP` surfaces instead of silently mutating a cell.
- Seed N-1 as `db_migrator` into `db_seed_stage`; run the repo seed script, or an FK/CHECK-aware synthetic generator inserting 5–10 boundary rows per table — an empty DB hides the worst skew (NOT NULL without default, narrowed VARCHAR, removed enum value).
- Freeze → `CREATE DATABASE db_template_base TEMPLATE db_seed_stage` (close connections first); cells clone from the template.
- Server administration — role creation and grants (`db_migrator`/`app_runtime`), the template freeze, and per-cell clones — lives in `internal/database`, not in the matrix: those are trusted server-side operations on the service that owns the server and its ledger, so the matrix orchestrates them and never hand-rolls DDL through the app-facing path.
- **[built]** constraints to respect: PGDATA lives on the bounded tmpfs (frozen OCI contract rejects writable mounts); the storage bound is tmpfs size + per-run lifetime — document it, never claim a byte bound the daemon doesn't enforce; credentials are `crypto/rand`-generated, injected only as official-image variables, returned in-memory, redacted from every rendered error. **Docker tmpfs counts against the container's memory limit**, so the memory bound is a formula, not a guess: server overhead + `shared_buffers` + (peak live clones × observed clone size) + WAL slack must stay inside the spec's `maxMemoryBytes`. A unit test asserts the formula's output; M7's CI run measures real clone sizes and lands them in **ADR 0015** with the final numbers — bounds are re-tuned then if the observed profile exceeds the computed one, never silently at integration time.

### Step 4 — Tier 1 lock-hazard probe (on a clone, before the matrix)
- `tx_reader`: `BEGIN; SELECT 1 FROM <touched tables>` holding ACCESS SHARE (live traffic analogue).
- Apply HEAD statements with `lock_timeout='1500ms'`, `statement_timeout='10s'`.
- Poll `pg_locks` every 50ms; blocking behind an AccessExclusive request ⇒ `FAIL_LOCK_HAZARD` (non-concurrent index, constraint without `NOT VALID`, type rewrite).
- Compare `pg_class.relfilenode` before/after: a changed relfilenode on an existing table means a full rewrite that would lock production.
- Statement-by-statement for multi-migration PRs; skew is computed against the cumulative post-migration state.

### Step 5 — The 2×2 matrix on template clones (all cells under `app_runtime`)

| Cell | App | DB | Catches | Your verdict |
|---|---|---|---|---|
| 0 | N-1 | N-1 | control; if it fails → abort | `INCONCLUSIVE_BROKEN_BASE` |
| 1 | N-1 | HEAD | forward skew: renames, narrowed types, NOT NULL w/o default, stricter enums | `FAIL_FORWARD_SKEW` |
| 2 | HEAD | N-1 | backward skew: HEAD reads new column/table unguarded | `FAIL_BACKWARD_SKEW` |
| 3 | HEAD | HEAD | target sanity | target pass/fail |

- Applicability comes from the rollout policy, not hardcoding: base/base and target/target always required; base/target when rollback or database-first; target/base when application-first or either. A cell marked not-applicable is *declared*, not passed **[built**: `domain.RequiredCells` + tests]**.
- **Cells serialize by default** — clone → run → drop — so peak tmpfs demand holds at roughly two clones inside the container memory bound (§4 Step 3). Parallel cells are unlocked only by a measured profile that proves headroom; the bound is re-derived from the formula either way.
- **Two credentials per run**: the migrator DSN (schema changes, seeding, template) and an `app_runtime` DSN (DML-only) returned under the same `Service` accessor rules — in-memory, copy-on-read, redacted from every rendered error. Cell workloads connect as `app_runtime`, which is also what makes hidden test-suite DDL surface instead of silently mutating a cell.
- In-container app verification (`VerifyModeTestSuite`/`SmokeAndReflect`) needs app containers to join the DB's run network, which the frozen OCI contract cannot express yet; that stays deferred to M8, when a stack adapter defines an application command. M6b cells are migration-evidence over the DSN and need no network attach.
- Two verification modes: `VerifyModeTestSuite` (with a `SKEWSIM_SKIP_MIGRATE=1` convention so N-1 suites don't re-migrate the HEAD schema) and `VerifyModeSmokeAndReflect` (boot app + health + introspection/`EXPLAIN`/`PREPARE` of extracted queries against the HEAD DB — proves queries bind without mutating data).
- Outbound HTTP isolated/classified so an unrelated flaky network test in Cell 0 becomes `INCONCLUSIVE_BROKEN_BASE`, not a false FAIL.

### Step 6 — Verdict & remediation engine
- Correlate SQLSTATE (`42703`, `23502`, `42P01`, `55P03`, …) ↔ exact DDL statement ↔ query site (`src/repos/user.ts:48`) and emit structured JSON: verdict enum, "Migration 004 line 3 broke N-1 query at …", and a deterministic expand–contract split-PR recipe.
- Rendering rules **[built]**: untrusted SQL/stderr never becomes agent instructions — strip ANSI/control chars, cap excerpts (~512 chars), wrap in explicit `untrusted_*` fields, and let skewsim generate the remediation template rather than echoing repository text.
- The engine can emit `PASS` only when every required cell executed and verified — cells not executed are unevaluated **[built: the rule and its falsification tests exist]**.

## 5. Failure modes & edge cases (merged register)

| Edge case | Why naive impls break | Handling |
|---|---|---|
| `CREATE INDEX CONCURRENTLY` inside a tx | Postgres forbids it in `BEGIN…COMMIT`; fails only in some runners | detect `CONCURRENTLY`/`ALTER TYPE … ADD VALUE`; require non-transactional directive support |
| ORM drift vs schema files | agent edits `schema.ts`, forgets generate | pre-matrix parity check |
| Multi-step backfills | copy/backfill migrations need N-1 writes *after* the backfill | cells execute the full N-1 write path; verify triggers/defaults keep working |
| Orphans/zombies | Ctrl+C mid-run leaves containers/app servers | `skewsim.run_id` + `created_at` labels, `Setpgid` children, `defer` cleanup on SIGINT/SIGTERM, startup reaper >15min; **[built]** ledger + `Run.Close` reconciliation is the durable version of this |
| Non-deterministic tests | Cell 0 fails on a clock test | control gate + network isolation ⇒ `INCONCLUSIVE_BROKEN_BASE` |
| Partial multi-migration PRs | 005 applies, 007 drops what 006 added | cumulative-state skew + per-statement lock probes |
| Naive `;` splitting / multi-statement `Exec` | cuts dollar-quoted bodies; pgx extended protocol rejects multi-statement | real lexer; per-statement Exec **[built]** |
| `E'…'` backslash strings | standard-conforming strings only | reject as a documented defect, never mis-split **[built]** |
| Heartbeat/lease loss mid-run | run silently stales; reaper may reap a live run | sentinel delivery once; watcher cancels the derived context; heartbeat-lost outranks every outcome **[built]** |
| Closed wait channel / post-exit inspect | zero result or lost exit code | closed channel = error; wait authoritative; detached bounded inspect **[built]** |
| Stale image pin | cached registry read matched neither index nor child manifest | double resolution hours apart + digest re-resolution test **[built]** |
| Sleep-based deadline tests | Windows timer granularity → 2-of-4 flakes | born-expired `WithDeadline(past)`; sweep for the pattern **[built]** |
| Package missing from CI | new package not registered in workflow | every milestone report lists CI registration; orchestrator adds in the same PR **[built]** |
| File changed between discovery and apply | TOCTOU inside one apply | re-read + re-checksum during apply; drift is classified **[built]** |
| Doc comments drift from code | docs not updated with the change | doc updates ride in the same change; review checks agreement **[built found and fixed]** |
| Dead resources (volume created only to be reaped) | "resource for the reaper" reasoning | create nothing without a consumer **[built: caught in review, removed]** |
| Unbounded cell concurrency exhausts the DB container | Docker tmpfs counts toward the container memory limit and template clones are physical copies | cells serialize by default (clone → run → drop); memory bound derived from the formula, unit-tested, measured in CI at M7 |

## 6. Security & threat model (merged; **[built]** = implemented and tested)

1. **Docker socket isolation** — never mounted inside execution containers; only the trusted orchestrator talks to the daemon. **[built]** mutation-tested.
2. **Egress-free rootless execution** — internal bridge whose only reachable peer is the DB; `--cap-drop=ALL`, `no-new-privileges`, pids/memory/cpus bounds, unprivileged numeric UID. **[built]** plus: read-only rootfs, no host binds, no host/proxy/default networking, digest-pinned platform-fixed images, default network `none`.
3. **Secret & `.env` quarantine** — exclude `.env*`, `*.pem`, `*.key` at capture; inject only synthetic ephemeral DSNs; scrub env values from logs. **[built]** plus: generated credentials, in-memory DSN accessor returning a copy, redaction with `Unwrap` preserved, and a test that walks the durable state directory proving the secret reaches zero files.
4. **Least-privilege DB roles** — `app_runtime` DML-only kills `COPY … FROM PROGRAM` and hidden DDL during tests.
5. **Prompt-injection sanitization** — bounded, control-stripped, structured `untrusted_*` fields; skewsim-authored remediation templates. **[built]** the sanitize/redaction layer and the no-verdict-field evidence records.
6. **Supply chain** — modular SDK pins, `go mod tidy` diffs reviewed per PR, dependency-graph pruning documented.

## 7. Agentic harness & CI

- **Hook** (Claude Code PostToolUse on schema/migration writes, or Stop): Tier 0 silent <50ms; Tier 1/2 only on schema touch; non-zero exit with concise JSON so the agent self-corrects before the human is pinged.
- **MCP** (`skewsim mcp`): stateless handlers; `skewsim_check` returns `{taskId, status:"working"}`; poll `tasks/get` / `tasks/cancel`; OTel context via `_meta`. Core is a stateless CLI over (run-id, workdir) — no session state anywhere.
- **GitHub Action**: reusable composite posting the matrix table (cells 0–3, lock hazard, expand–contract recipe) on PRs.
- **CI**: the §9 matrix on every PR; Linux is the authority for `-race` and real Docker; static Linux builds; branch protection per ADR-10.

## 8. Golden validation corpus (release gate)

Ten synthetic mini-repos, deterministic, no flakes:

1. `rename-column-breaking` → Cell 1 `FAIL_FORWARD_SKEW`
2. `add-notnull-no-default` → Cell 1 `FAIL_FORWARD_SKEW` on seeded rows
3. `add-nullable-column-head-reads-unguarded` → Cell 2 `FAIL_BACKWARD_SKEW`
4. `blocking-create-index` → Tier 1 `FAIL_LOCK_HAZARD` under ACCESS SHARE
5. `table-rewrite-type-narrowing` → relfilenode rewrite + truncation on seeded strings
6. `forgotten-migration-file` → caught by drift parity pre-check
7. `safe-expand-phase` (nullable + dual-write + `CREATE INDEX CONCURRENTLY`) → **PASS all cells + lock probe** — the false-positive canary
8. `dirty-uncommitted-agent-edit` → tested without touching the caller's tree
9. `broken-base-commit` → `INCONCLUSIVE_BROKEN_BASE`
10. `prompt-injection-and-env-leak-attempt` → `.env` excluded; output strictly sanitized

Extend with the fault-injection set (Docker unavailable, image pull failure, DB start failure, migration failure, execution timeout, context cancellation, log/evidence failure, heartbeat loss, cleanup failure, missing matrix evidence) — none may ever emit `PASS`.

## 9. Engineering protocol (what makes the above repeatable)

**Environment truths** — Windows dev, Linux target; `-race` and real Docker are CI-only and must be reported as such, never claimed; PowerShell env syntax; Windows test traps (MAX_PATH, TempDir cleanup, timer granularity) get explicit skips, not CI surprises.

**Agent orchestration** — one agent per scope, verified liveness before any relaunch; the initial prompt carries the full frozen contract, allowed files, forbidden ops, verification matrix, and report format (no mid-run corrections); effort matched to complexity; free-provider fallback. The agent owns its package; **the orchestrator owns CI registration** for it in the same milestone.

**Verification matrix (before every merge)** — `gofmt -l .` silent · `go vet ./...` · `go test ./...` · `-count=5` on the core packages · `-race ./...` (CI) · `SKEWSIM_TEST_DOCKER=1` gated integration for every runtime package (CI) · static linux amd64/arm64 builds · `git diff --check` · falsification for each new invariant · security sweep (socket, credentials, networking, writable mounts, bounds, false-PASS path) · doc/code agreement.

**Git** — conventional scoped commits; focused branches; squash merges; the ADR-10 merge runbook; never leave protection relaxed; prune remotes.

**Reusable harness per package** — package-local failure taxonomy with single-`Unwrap` wrappers and redaction; a fake at each boundary (fake runtime, scripted SQL driver behind an `openSQL` seam); one gated Docker integration file with immediate cleanup registration; detached bounded contexts for cleanup/evidence; bounded reads with truncation flags; deterministic tests only (born-expired contexts, injected seams, no sleeps).

## 10. Definition of done

Tier 0 gate + zero-destructive capture + hardened sandbox + controlled execution + per-run PostgreSQL with template cloning + migration engine + lock probe + matrix verdicts, wired behind the CLI, hooks, MCP, and the Action — with the golden corpus and fault-injection gate proving that no infrastructure condition, no missing cell, and no unevaluated cell can ever be reported as compatibility success.

**Reality check for a from-scratch team:** through M6a of this roadmap is already built and green on Linux CI in the prototype (run/OCI/sandbox/execution/database/migrations). The scars in §4–§6 are the map of what not to re-learn: the frozen-contract-vs-trusted-service storage decision, the lexer, the tracking table, the outcome precedence, the digest procedure, the protection-restore runbook, and the concurrency rule are all things the prototype discovered the expensive way — take them as given.