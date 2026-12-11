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

**ADR-9 — Durable ledger + one shutdown path.** Every created resource is recorded under a stable key before creation and removed in dependency order after verified removal; `Run.Close(ctx, terminal)` is the single shutdown path owning lease completion, heartbeat shutdown, reconciliation, and terminal persistence. **[built]**, including the crash-reconcile tests.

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
| M2 | OCI runtime | `Runtime` + Docker adapter, readiness, frozen failure kinds, digest+platform verification | fake suite + real Docker lifecycle/OOM/not-found tests |
| M3 | Hardened sandbox | `SandboxSpec` compile, policy validation, per-run internal network, ledger discipline | mutation-tested escape invariants |
| M4 | Controlled execution | supervised command, outcome precedence, bounded evidence, no-verdict records | fake-runtime outcome/cleanup matrix + real Docker hardened command |
| M5 | DB service | per-run Postgres, roles, tmpfs PGDATA, digest pin, readiness, cleanup | real Docker: identity, hardening, no ports, credentials isolated |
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
creates durable run state; and the single shutdown path — `Close(ctx)` rejects
new work with `STORE_CLOSED`, drains in-flight operations within the given
context, then closes the root, while reclaiming per-run lock slots so a
long-lived store's map is bounded by concurrency rather than by runs touched;
and the deterministic, idempotent `RepairLedger`, which recovers a crash-torn
ledger tail by dropping at most one incomplete final line and validating the
retained history with the same code the read path uses; and the lease layer —
`AcquireLease`, `Heartbeat`, and generation-fenced writes on every mutating
path, with stale-lock reclamation gated on the durable lease and reads that
stay inspectable after a crash.

Landed in `internal/run`: the lifecycle manager — `Create`, `Start`,
`Heartbeat`, `Finish` (the one shutdown path, which also releases the lease),
`Reclaim` (new generation plus ledger repair in one critical section), and
`Inspect` with a derived lease state — behind the `skewdeploy run create` and
`inspect` commands. Landed in `internal/runstore`: the resource ledger — a
bounded, atomically replaced `resources.json` set per run (see
`docs/adr/0005-resource-ledger.md`), with `AddResource` recording an entry
under a stable key before the resource exists, `RemoveResource` marking a
removal only after verified cleanup and idempotently afterwards, and
`LEDGER_RESOURCE_ADDED`/`REMOVED` audit events appended in the same fenced
critical section as the write.

Still open: the shutdown path *over* resources — `Run.Close` closing them in
reverse dependency order, recording close errors instead of dropping resources
— the heartbeat loop, crash reconciliation writing terminal `ERROR` records,
and the `run list`/`reconcile` commands. Those consume the ledger that just
landed; they do not change it. The ledger-tail repair and the lease work are
fault findings on the store primitives, not new product behaviour.

The defects found while building the store are now guarded mechanically, not
just fixed: `internal/arch` enforces the process boundary, the M1 layering,
no-sleep and justified-skip test rules, no panics in product code, and the
injected store clock, all by parsing real sources with `go/ast`. The store's
own invariants have one canonical test each — every mutating method is fenced,
every operation retires its admission exactly once, and every failure is a
classified error labelled with the caller's operation — so a new public method
that breaks one of those contracts fails a named test.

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