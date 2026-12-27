# ARCHITECTURE.md

Technical reference for the skewdeploy codebase: stack, layout, conventions,
data schemas, invariants, and the areas that are frozen.

This document describes **what exists and why it is shaped this way**. It does
not restate the day-to-day execution rules: `AGENTS.md` is the single source of
truth for commands, prohibitions, boundaries, and the definition of done. If this
file and `AGENTS.md` ever disagree, `AGENTS.md` wins and this file is the bug.

Roadmap and milestone history live in `PLAN.md`. Per-decision rationale lives in
`docs/adr/`. Public usage lives in `README.md`.

---

## 1. Tech stack and exact dependency versions

### Language and toolchain

| Item | Value | Where pinned |
|---|---|---|
| Language | Go 1.27.5 | `go.mod` `go 1.27.5` |
| CI Go | 1.27.5 | `.github/workflows/ci.yml` (`setup-go`) |
| Secret-scan Go | 1.27.4 | `.github/workflows/secret-scanning.yml` |
| Module path | `github.com/dhjohan/skewdeploy` | `go.mod` |
| Binary entry point | `./cmd/skewdeploy` | `cmd/skewdeploy/main.go` |
| Static build | `CGO_ENABLED=0`, Linux `amd64` + `arm64` | CI `static-build` job |

The product is a single static Go binary. `CGO_ENABLED=0` is a release
requirement, not a convenience: the binary is distributed and must not depend on
a host C runtime.

### Direct module dependencies

| Module | Version | Role |
|---|---|---|
| `github.com/containerd/errdefs` | v1.0.0 | Daemon error classification |
| `github.com/distribution/reference` | v0.6.0 | Canonical image-reference parsing |
| `github.com/jackc/pgx/v5` | v5.13.0 | Pure-Go PostgreSQL driver/DSN handling |
| `github.com/moby/moby/api` | v1.57.1 | Docker API types |
| `github.com/moby/moby/client` | v0.6.4 | Docker client |
| `github.com/opencontainers/go-digest` | v1.0.0 | Digest validation |
| `github.com/opencontainers/image-spec` | v1.1.1 | OCI image descriptors |

Notes:

- The Docker integration deliberately uses the **modular** Moby packages
  (`moby/client` + `moby/api`), never the `+incompatible` monorepo, which drags
  test and OpenTelemetry dependencies into the module graph.
- PostgreSQL access is pure Go (`pgx`); there is no `lib/pq` and no cgo driver.
- The indirect block in `go.mod` (OpenTelemetry, `go-winio`, `puddle`, `x/sync`,
  `x/sys`, `x/text`, etc.) is pulled in by the Moby and pgx graphs. Do not import
  an indirect dependency directly without promoting it and updating `go.mod` in
  the same change.

### Pinned CI and tooling

| Tool | Version | Where |
|---|---|---|
| `golangci-lint` | v2.16.0 | CI + `AGENTS.md` |
| `govulncheck` | v1.10.0 | CI + `AGENTS.md` |
| `gitleaks` | v8.30.1 | CI + `AGENTS.md` + `.gitleaks.toml` |
| `actions/checkout` | v7.0.1 (SHA pinned) | both workflows |
| `actions/setup-go` | v7.1.0 (SHA pinned) | both workflows |

### Stack split

| Layer | Technology | Package |
|---|---|---|
| Git inspection | `git` subprocess, fixed argv | `internal/source` |
| Durable state | Filesystem (`os.Root`, fsync, atomic replace) | `internal/runstore` |
| Containers | Docker Engine API | `internal/oci` |
| Database | PostgreSQL, official image, digest-pinned | `internal/database` |
| Orchestration | Pure Go, stdlib `context` | `internal/run` |

There is no web server, no message broker, no ORM, and no external state store.
Each run owns a directory of files and, when it reaches the database milestone, a
single ephemeral PostgreSQL container.

---

## 2. Folder structure

```
skewdeploy/
├── AGENTS.md                 Canonical execution rules (authoritative)
├── ARCHITECTURE.md           This file
├── PLAN.md                   Roadmap, milestone status, as-built history
├── README.md                 Public overview and CLI usage
├── go.mod / go.sum           Module + pinned dependency graph
├── .gitleaks.toml            Secret-scanning policy (inherits default rules)
├── .githooks/                Tracked hooks (core.hooksPath)
├── .github/
│   ├── workflows/ci.yml      Verify + static Linux builds
│   ├── workflows/secret-scanning.yml
│   ├── PULL_REQUEST_TEMPLATE.md
│   └── dependabot.yml
├── cmd/skewdeploy/main.go    Process wiring only; no domain rules
├── docs/adr/                 ADR 0001–0015, one decision each
└── internal/                 All product code
```

### `internal/` package map

| Package | Responsibility | May import (product) |
|---|---|---|
| `internal/domain` | Pure contracts: statuses, transitions, bounds, schema versions, ledger ordering, gate/snapshot/execution/verdict types | stdlib only (enforced) |
| `internal/redact` | Pure bounded, control-stripping, credential-scanning text sanitization | stdlib only (enforced) |
| `internal/source` | The **only** package allowed to execute Git, through fixed argv arrays | `domain`, `redact` |
| `internal/diffgate` | Tier 0 changed-path / migration detection | `domain`, `source` |
| `internal/snapshot` | Zero-destructive base + dirty-tree capture | `domain`, `source`, `redact` |
| `internal/runstore` | The **only** package that creates/replaces/removes durable run state | `domain` |
| `internal/run` | Lifecycle manager: create, start, heartbeat, finish, close, reconcile, reclaim, inspect | `domain`, `runstore`, `redact`, `oci` (close verifier) |
| `internal/oci` | Runtime contract, frozen failure taxonomy, Docker adapter, fake | `domain`, `redact` |
| `internal/sandbox` | Hardened `ContainerSpec` compilation and policy validation | `domain`, `oci` |
| `internal/execution` | One supervised command, outcome precedence, bounded evidence | `domain`, `oci`, `sandbox`, `redact` |
| `internal/database` | Trusted per-run PostgreSQL service, identity model, privileges | `domain`, `oci`, `redact` |
| `internal/cli` | Parsing, exit codes, JSON rendering | `domain`, `run`, `oci`, `diffgate`, `snapshot` |
| `internal/arch` | AST-based guards enforcing the boundaries in this file | stdlib + `go/ast` |
| `internal/version` | Phase 0 build metadata only | stdlib |

Dependency direction is toward pure code:

```
cmd -> cli -> run -> {domain, runstore, redact}
cmd -> cli -> diffgate -> {domain, source}
database -> {domain, oci, redact}
execution -> {domain, oci, sandbox, redact}
```

`internal/arch/guards_test.go` parses real sources and fails the build when a
package reaches outside its allowlist, when a second process executor appears,
when tests sleep, when product code panics, or when `runstore` reads the wall
clock directly. The allowlists are the enforcement; prose here is only the map.

### Durable state layout

`runstore` owns `$STATE_ROOT/runs/<run-id>/`:

```
runs/<run-id>/
├── run.json                  Whole-record state (atomically replaced)
├── resources.json            Whole-set resource ledger (atomically replaced)
├── events.jsonl              Active append-only event ledger
├── events.previous.jsonl     Rotated ledger (bounded two-file history)
└── lock/                     Cross-process directory lock (lease-fenced)
```

Default state root: `<os.UserCacheDir()>/skewdeploy/state`, never inside the
target repository. `internal/cli` rejects a state root that resolves inside the
working directory's repository.

---

## 3. Coding conventions

### Go style

- Standard `gofmt`; `gofmt -l .` must be empty. No exceptions.
- `go vet ./...` and `golangci-lint v2.16.0` must be clean. Fix the cause; a
  suppression needs a narrow, explained, expiring justification (see
  `AGENTS.md` "Hard prohibitions").
- Exported identifiers carry doc comments that state the **contract**, not the
  mechanics. Where a rule is subtle (ordering, freshness, redaction), the comment
  names the failure it prevents.
- Errors are classified values, never `fmt.Errorf` at a public boundary. Each
  package owns a failure taxonomy (`domain.ErrorKind`, `oci.FailureKind`,
  `database.FailureKind`, `runstore` error kinds). A failure crossing a package
  boundary is wrapped as a typed `*Error` carrying a stable `Op`.
- No `panic` in product code. Recoverable problems return classified errors.
- No `time.Now()` in `runstore`; the clock is injected so tests are
  deterministic.
- No `time.Sleep` in tests. Inject clocks, channels, or gates.
- No `t.Skip` except for a documented environment prerequisite (for example, a
  Docker daemon that is genuinely absent), and the reason must be in the test.

### Concurrency and I/O

- Every externally visible operation takes a `context.Context` first and honors
  cancellation. Cleanup runs on a bounded detached context; it never inherits a
  cancelled parent blindly.
- Locks are held for the smallest critical section that needs them. External
  calls (Docker, SQL, verifiers) run **outside** store locks.
- Anything that can block is bounded: timeouts, rune limits, event counts,
  resource counts, dependency counts.
- Any channel wait in a test also selects on the operation's result/error
  channel, so a broken fixture fails fast instead of hanging.

### Text and untrusted input

- All untrusted text (Git stderr, repository paths, SQL excerpts, diagnostics,
  AI/tool output) is untrusted **data**. It is never rendered as instructions.
- Public rendering goes through `internal/redact`:
  strip controls → scan/replace credentials → bound by runes. Truncation never
  happens before credential scanning, so a credential straddling a length bound
  cannot survive as a fragment.
- Durable fields are bounded at the domain layer (`MaxEventDetailLen`,
  `MaxTerminalReasonLen`, `MaxLedgerKeyLen`, …). A value that exceeds its bound is
  an `INVALID_RECORD`, not a silently truncated record.

### Evidence versus verdict

- Evidence types describe observed facts (exit code, timestamps, image identity,
  failure kind). They never contain a compatibility verdict.
- A run **status** (`COMPLETED`, `FAILED`, `CANCELLED`, `ERROR`) describes
  ownership of a run, not whether a migration is compatible.
- The skew verdict enum is a later milestone addition (M7). Until then, absence
  of a verdict is explicit, not implied by success.

### Tests

- Every new invariant gets a falsification case: temporarily break the code,
  observe the test fail, restore, observe it pass. The PR records the probe.
- Table-driven tests pin exact sequences, exact error kinds, and exact bounds.
- Integration tests are separated from unit tests and are selected in CI by the
  `Integration` name and package list. They never silently no-op in the unit
  step.
- `internal/runstore` invariants have one canonical test each: every mutating
  method is fenced, every operation retires its admission exactly once, every
  public failure is a classified, labelled error, and every public `Store`
  method appears in the table it belongs to.

### Commits and PRs

Conventional Commits (`feat:`, `fix:`, `sec:`, `test:`, `docs:`, `chore:`,
`ci:`, `refactor:`). One focused branch and one PR per coherent change. Never
commit to `main`, never force-push, never bypass hooks. Each PR lists the exact
verification commands and observed results.

---

## 4. Database schema

There are two distinct schemas. Confusing them is a design error: one is
transient PostgreSQL state inside a disposable container, the other is durable
file state on the host.

### 4.1 PostgreSQL (per-run, ephemeral)

Defined in `internal/database` and frozen by ADR 0013. Everything lives inside a
per-run container whose `PGDATA` is a bounded tmpfs; nothing survives the
container.

Fixed identifiers (constants, never caller input):

| Name | Value |
|---|---|
| Maintenance database | `postgres` |
| Run database | `db_seed_stage` |
| Migrator role | `db_migrator` |
| Application role | `app_runtime` |
| Privilege probe table | `public.skewdeploy_priv_probe` |

Bootstrap, executed over the superuser session against `postgres`:

```sql
CREATE ROLE db_migrator  LOGIN PASSWORD '<generated>' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
CREATE ROLE app_runtime  LOGIN PASSWORD '<generated>' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
CREATE DATABASE db_seed_stage OWNER db_migrator;
REVOKE CONNECT ON DATABASE postgres FROM PUBLIC;
```

Grants, executed against the run database:

```sql
REVOKE ALL ON DATABASE db_seed_stage FROM PUBLIC;
GRANT CONNECT ON DATABASE db_seed_stage TO db_migrator, app_runtime;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT CREATE, USAGE ON SCHEMA public TO db_migrator;
GRANT USAGE ON SCHEMA public TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_runtime;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
  GRANT USAGE, SELECT ON SEQUENCES TO app_runtime;
```

The privilege model is **verified**, not assumed. Startup:

1. Reads `pg_catalog.pg_roles` and asserts both roles exist with exactly
   `NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS` and `LOGIN`.
2. Creates the probe table as `db_migrator` and inserts a row.
3. Reads and inserts as `app_runtime` (DML must work).
4. Asserts `app_runtime` DDL, role creation, and table drop are denied with
   SQLSTATE `42501` (insufficient_privilege), and only that state.
5. Drops the probe table.

Any other outcome is `PRIVILEGE_MISMATCH`; a startup that cannot prove the
boundary fails. Credentials are `crypto/rand`-generated, validated against a
restricted alphabet, held in memory, returned only through the service's
accessor, and redacted from every rendered error. DDL password clauses are the
one place a credential is interpolated into SQL, which is safe only because the
alphabet is proven.

Container shape: read-only rootfs, two tmpfs mounts (`PGDATA`, socket dir), no
published ports, per-run internal bridge, digest-pinned image and platform.
The service never removes resources and never terminalizes a run; verified
removal stays with the run close path.

Not yet implemented (M6b): seed/freeze/template cloning, per-cell databases,
and the `internal/migrations` tracking table. ADR 0014 fixes that contract.

### 4.2 Durable run state (host files)

Defined in `internal/domain/run.go` and persisted by `internal/runstore`. These
are versioned, public compatibility surfaces.

Schema version strings:

| Surface | Version |
|---|---|
| Run record | `skewdeploy.run.v1` |
| Event ledger | `skewdeploy.run-events.v1` |
| Resource ledger | `skewdeploy.ledger.v1` |
| Public run report | `skewdeploy.run-report.v1` |
| Public run list | `skewdeploy.run-list.v1` |

#### `run.json` — `domain.RunRecord`

```json
{
  "schemaVersion": "skewdeploy.run.v1",
  "runId": "lowercase-segment",
  "status": "CREATED | RUNNING | CANCELLING | COMPLETED | FAILED | CANCELLED | ERROR",
  "createdAt": "RFC3339",
  "updatedAt": "RFC3339",
  "lease": {
    "holder": "lowercase-segment",
    "acquiredAt": "RFC3339",
    "lastHeartbeatAt": "RFC3339",
    "expiresAt": "RFC3339",
    "generation": 1
  },
  "terminal": {
    "outcome": "COMPLETED | FAILED | CANCELLED | ERROR",
    "finishedAt": "RFC3339",
    "reason": "bounded, redacted",
    "reconciled": false
  },
  "error": { "kind": "...", "message": "bounded, redacted" }
}
```

Allowed transitions (everything else fails closed):

```
CREATED    -> RUNNING
RUNNING    -> CANCELLING | COMPLETED | FAILED | ERROR
CANCELLING -> CANCELLED  | ERROR
terminal   -> (none; TERMINAL_IMMUTABLE)
```

#### `events.jsonl` — `domain.RunEvent`

One JSON object per line, append-only, sequence-contiguous from 1:

```json
{"seq":1,"ts":"RFC3339","type":"RUN_CREATED","from":null,"to":"RUNNING","detail":"...","redacted":true}
```

Event types: `RUN_CREATED`, `RUN_STATUS_CHANGED`, `LEASE_ACQUIRED`,
`LEASE_HEARTBEAT`, `LEASE_RECLAIMED`, `LEDGER_RESOURCE_ADDED`,
`LEDGER_RESOURCE_REMOVED`, `LEDGER_RESOURCE_CLOSE_FAILED`, `RUN_CLOSE_STARTED`,
`RUN_CLOSE_FINISHED`, `RUN_RECONCILED`. `detail` is always `redacted: true`.

#### `resources.json` — `[]domain.LedgerResource`

```json
[{
  "key": "container:abc",
  "kind": "container",
  "createdAt": "RFC3339",
  "removedAt": "RFC3339",
  "verifiedRemoved": true,
  "closeError": { "kind": "...", "message": "..." },
  "dependsOn": ["network:abc"]
}]
```

An entry exists **before** the resource is created and is marked removed only
after verified cleanup. `DependsOn` is a creation dependency; close order is the
reverse, computed deterministically and lexicographically.

#### Bounds (all enforced by `domain`)

| Field | Bound |
|---|---|
| Run ID | 8–64 chars, lowercase `[a-z0-9-]`, no leading/trailing `-` |
| Lease holder | 1–64 chars, lowercase `[a-z0-9-]` |
| Event detail | ≤ 512 runes |
| Terminal reason | ≤ 512 runes |
| Ledger key | ≤ 128 chars, `[a-z0-9_-:]` |
| Ledger kind | ≤ 64 chars, `[a-z0-9_-]` |
| Dependencies per entry | ≤ 32 |
| Events per run | ≤ 4096 (two rotated files) |
| Resources per run | ≤ 64 |

#### Durability rules

- Whole-document files are written to a fresh unpredictable temp file with
  `O_CREATE|O_EXCL`, flushed, then atomically renamed into place.
- The event ledger appends and fsyncs; a newly created ledger also fsyncs its
  directory entry.
- `RepairLedger` may drop at most one incomplete final line and re-validates the
  retained history with the read path's own code.
- Every mutation is fenced by the lease generation; an expired or reclaimed
  lease cannot write.
- Terminal records are immutable on every write path, including both event-append
  paths (public and transactional).

---

## 5. Core invariants

These hold across the codebase. Each is backed by at least one named test; many
are mutation-tested.

1. **No target-repository mutation.** Git runs only through `internal/source`
   with fixed argv. No `checkout`, `reset`, `stash`, `update-ref`, worktree
   disablement, or index writes against the user's repository.
2. **Record before create.** A resource ledger entry is durable before the
   resource exists; removal is durable only after verified removal.
3. **One writer per run.** Cross-process directory locking plus lease generation
   fencing. Stale locks are reclaimed only through the durable lease.
4. **Terminal is immutable.** No transition out of a terminal status, no event
   append, no lease on a terminal record.
5. **Evidence is not a verdict.** Infrastructure failures (`CANCELLED`,
   `TIMEOUT`, `DAEMON_UNAVAILABLE`, …) can never serialize as workload success or
   compatibility pass.
6. **Untrusted text is bounded and redacted.** Controls stripped, credentials
   replaced, rune-bounded, and marked `redacted: true` before persistence or
   rendering.
7. **Schema versions are frozen per surface.** Changing a persisted shape means a
   new version string and an ADR, not an in-place edit.
8. **The OCI failure taxonomy is frozen.** Adding a kind requires an ADR; other
   packages carry the OCI kind as an attribute rather than extending it.
9. **Credentials never leave memory in a rendered form.** DSNs are copy-on-read,
   validated, and redacted from errors; passwords are never logged.
10. **Containers are hardened by construction.** Digest-pinned image, non-root
    numeric UID, memory/CPU/PID bounds, read-only rootfs, cap-drop ALL,
    no-new-privileges, no binds, no daemon socket, never privileged, network
    `none` unless the run's internal bridge is explicitly named.
11. **The database identity boundary is proven at startup.** Migrator DDL works;
    application DDL is denied with `42501`; the maintenance database is locked
    out.
12. **The close path is resumable and refuses to terminalize on unverified
    resources.** A crash or cancellation mid-sweep leaves durable partial
    progress; a retry skips already-removed entries and re-attempts only the
    unverified ones. `Close` terminalizes only when every ledger resource is
    verified removed; if any verification failed, it returns a classified error
    and writes no terminal record (the run stays `RUNNING` and resumable, with
    its lease renewed across the sweep). See ADR 0015.
13. **The store is closed once.** `Store.Close` rejects new work with
    `STORE_CLOSED`, drains in-flight operations, then closes the root. No
    operation retires admission twice.
14. **Architecture is enforced mechanically.** `internal/arch` fails on a
    boundary violation, a second process executor, a sleep-based test, an
    unjustified skip, a product-code panic, or a wall-clock read in `runstore`.

---

## 6. Do not touch

The items below are frozen contracts or deliberately restricted areas. Changing
one requires an ADR, a migration story for persisted data, and the full
verification matrix.

### Frozen public compatibility surfaces

- `domain.RunSchemaVersion`, `RunEventsSchemaVersion`, `LedgerSchemaVersion`,
  `RunReportSchemaVersion`, `RunListSchemaVersion` and the JSON shapes they name.
- `domain.RunStatus` / `RunOutcome` values and the transition table.
- `domain.RunEventType` values.
- `oci.FailureKind` (14 kinds). Additions are ADR-level.
- The on-disk file names under `runs/<run-id>/` (`run.json`,
  `resources.json`, `events.jsonl`, `events.previous.jsonl`, `lock/`).
- The PostgreSQL identifiers in `internal/database` (`db_seed_stage`,
  `db_migrator`, `app_runtime`) and the privilege model in ADR 0013.
- CLI exit-code and stdout rules: stdout is empty on failure; JSON is path-free;
  success is printed only after the durable transition commits.

### Restricted code

- **`internal/source` is the only package that may execute Git.** Any new Git
  call goes there, uses fixed argv, and is covered by `internal/arch`.
- **`internal/runstore` is the only package that may create, replace, or remove
  durable run-state files.** Do not write run state from `run`, `database`, or
  `cli`.
- **`internal/database` must not remove resources, terminalize a run, or import
  `run`/`runstore`.** Recording goes through the injected `Recorder`.
- **`internal/domain` and `internal/redact` are pure.** No I/O, no processes, no
  external packages; the import allowlist is enforced.
- **`cmd/` wires dependencies only.** Domain rules do not belong there.
- **`internal/version` is Phase 0 only.** Do not add product behavior.
- **Generated or vendored code is never hand-edited.** If a directory is
  generated, its package documentation marks the boundary.

### Frozen outputs and evidence

- `ExecutionEvidence` (`skewdeploy.execution.v1`) contains no command text and
  no verdict.
- `SnapshotReport`, diff-gate output, and run reports contain no host path,
  credential, or compatibility verdict.
- `internal/redact` order is fixed: strip → scan → bound. Do not reorder.
- The event `detail` field is always marked redacted; never persist raw output.

### Deliberately deferred

Do not implement these ahead of their milestone without an ADR and explicit
authorization:

- Migration application and the M6a tracking table (ADR 0014 contract is frozen;
  implementation is paused).
- Template cloning, per-cell databases, and the 2×2 matrix (M6b).
- Lock-hazard probe and verdict engine (M7).
- Stack adapters (M8).
- Harness, hooks, MCP task server, GitHub Action (M9).
- Golden corpus (M10).

Also out of scope unless explicitly authorized: rewriting pushed shared history,
force-pushing, bypassing hooks, deleting remote branches, rerunning or merging
PRs, and changing branch protection.

### Environment cautions

- The default development host may have no Docker daemon and no C compiler.
  `-race` and real-Docker evidence are Linux-CI-only; do not claim they ran
  locally.
- Docker Hub unauthenticated pull limits can fail the real-PostgreSQL
  integration step (`IMAGE_FAILED` with `toomanyrequests`) even when the code is
  correct. Classify it as infrastructure, then rerun; do not weaken the test.

---

## References

- `AGENTS.md` — canonical commands, prohibitions, boundaries, definition of done.
- `PLAN.md` — milestones, gates, and as-built history.
- `README.md` — public overview and CLI usage.
- `docs/adr/0001`–`0014` — one decision record per architectural choice.
