# ADR 0014 — Raw-SQL migrations

## Status

Accepted (M6a contract; gate open). This ADR freezes the design for the raw-SQL
migration engine before implementation starts. It is not evidence that a
migration was applied, that any schema is compatible, or that M6a is complete.
The real-PostgreSQL gate remains open until the implementation proves it.

## Context

M5 delivered a per-run PostgreSQL service with two scoped identities:

- `db_migrator`, which owns DDL in the run database;
- `app_runtime`, which has DML-only access to objects the migrator creates.

M6a is the layer that receives a set of raw `.sql` files and applies them to
that service without guessing, mutating history silently, or converting an
infrastructure failure into a compatibility result. Earlier milestones already
depend on three rules that remain non-negotiable:

- evidence is not a verdict;
- failures cross API boundaries as classified errors, never as prose-only
  strings;
- credentials and untrusted text are never rendered, persisted, or logged.

The migration engine sits between a possibly hostile repository and a trusted
database service. It must be deterministic enough to gate later work, but it
must not become a workflow engine, ORM migration generator, or compatibility
checker.

## Decision

Create `internal/migrations`, a Linux-hosted database migration engine for
flat, raw PostgreSQL migration files.

The engine has four explicit phases:

1. **Discover** the direct children of one migration directory, validate their
   names and bounds, and fingerprint their exact bytes.
2. **Parse** each accepted file with a PostgreSQL-aware lexer that preserves
   statement order and source positions.
3. **Preflight** the complete discovered set against one tracking table under
   a session-level advisory lock.
4. **Apply** pending files in numeric order, one bounded transaction per
   ordinary file, with a separate explicit contract for non-transactional
   files.

Each invocation returns bounded in-memory evidence. It does not return a skew
verdict, create a CLI, persist a separate report, or manage OCI resources.

### Goals

- Deterministic ordering and execution.
- Fail-closed discovery and drift detection.
- Atomic completion of one ordinary migration file.
- Idempotent reapplication of an unchanged migration set.
- Safe handling of dollar-quoted function bodies, comments, and quoted text.
- Safe handling of statements PostgreSQL cannot run inside a transaction.
- Classified failures with enough structure for callers to branch on them.
- No secret or SQL text leaves the execution boundary.

### Non-goals

- no ORM adapters, schema introspection, or migration generation;
- no baseline seeding or synthetic row generation;
- no template freezing, template cloning, or matrix cells;
- no lock-hazard probe or compatibility verdict;
- no CLI, MCP, hook, GitHub Action, or queue integration;
- no durable migration-report store;
- no down migrations, migration squashing, or repair command;
- no execution through `app_runtime`;
- no automatic rewriting of a failing migration;
- no support for recursive directory discovery.

`rollback` in this ADR means PostgreSQL rollback of the file currently being
applied. It never means reversing a previously committed migration.

## Package boundary and dependencies

The new package is `internal/migrations`.

```text
internal/migrations → { internal/domain, internal/database, internal/redact }
```

Rules:

- Its public SQL connection input is `database.DSN`, never a plain string.
- It defines private interfaces for the small DB/transaction surface it needs.
  Tests inject fakes; production opens pgx/v5 through `database/sql`.
- It must not import `internal/run`, `internal/runstore`, `internal/oci`, or
  `internal/execution`.
- It must call `domain` only for shared validation and report primitives.
- It must call `redact` for any untrusted text that can cross an error boundary.
- Test-only files may compose the package with `internal/run` and
  `internal/database` to reproduce the future M6b control flow.
- No new module dependencies are expected. `pgx/v5` is already pinned.

The package is a library. It does not decide when a file should run relative
to a matrix, seed phase, or lock probe; those are later orchestration concerns.

## Discovery contract

### Directory selection and path safety

The caller supplies one migration directory. The engine examines only direct
children and never follows a subdirectory. It opens the root with `os.Root`
so every file access remains beneath the selected directory.

The following inputs are rejected before any database connection:

- an empty, missing, unreadable, or non-directory path;
- an absolute path presented as a file identifier;
- spaces, NULs, controls, or path separators inside an individual file name;
- symlinks, fifos, sockets, devices, and other non-regular files;
- a file whose open-time device/inode/size identity changes during reading;
- files whose names fail the grammar below;
- duplicate normalized versions;
- more than 256 accepted files;
- more than 1 MiB in one file;
- more than 16 MiB across the migration set;
- more than 1024 executable statements in one file.

An empty directory is rejected with a discovery failure. An empty or
comment-only SQL file is rejected as a migration file. M6b decides not to call
the engine when there is no schema change; the engine does not guess that an
empty set is intentional.

### File grammar

Only this shape is accepted:

```text
<decimal-version>_<name>.sql
```

`<decimal-version>` is one or more ASCII digits with value at most
`math.MaxInt64`. Leading zeroes are accepted. `<name>` is
`[A-Za-z0-9][A-Za-z0-9._-]{0,63}`. The extension is exactly lowercase `.sql`.

Examples:

```text
001_initial.sql
002_add_nullable_email.sql
000000010_backfill_usage.sql
```

Examples rejected:

```text
1.sql                 # missing name segment
01_init.SQL           # extension is case-sensitive
001-init.sql          # missing underscore and wrong name separator shape
001/init.sql          # nested path
+1_init.sql           # sign is not a decimal version
```

`1_a.sql`, `001_a.sql`, and `0001_a.sql` normalize to the same version and are
duplicates. A duplicate is a discovery failure; the engine never picks one.

File order is numeric by version. If two accepted names normalize to the same
version, discovery fails before ordering is used to pick one.

### Exact bytes and TOCTOU prevention

The discovery pass reads every accepted file exactly once to establish size,
UTF-8 validity, statement count via the lexer, and SHA-256 over the exact
bytes. It does not normalize newlines or encoding.

Before applying a file, the engine opens it again under the same root, reads
at most the per-file bound again, verifies regular-file identity as far as the
platform can establish it, and recomputes SHA-256. The bytes hashed at this
point are the bytes sent to PostgreSQL.

If the file disappeared, changed size, changed digest, or fails to decode as
strict UTF-8, the engine returns `SOURCE_CHANGED` before executing that file.
It never executes a different file under a previously discovered checksum.

## PostgreSQL-aware lexing

The lexer is a deterministic byte/rune state machine. It does not split on
semicolons, and it is not based on a general SQL grammar. Its job is narrower:
find real top-level statement boundaries and preserve text exactly.

It recognizes:

- ordinary top-level statements;
- `'...'` strings with doubled `''` escaping;
- `"..."` identifiers with doubled `""` escaping;
- line comments starting with `--`;
- nested block comments with `/* ... /* ... */ ... */`;
- dollar-quoted strings, including `$$...$$` and `$tag$...$tag$`;
- arbitrary statement payload inside those quoted or commented regions;
- CRLF, LF, and mixed line endings while retaining byte offsets for errors.

It rejects the input rather than guessing when it sees:

- an unterminated string, quoted identifier, block comment, or dollar quote;
- an invalid or mismatched dollar-quote tag;
- `E'...'` strings, because backslash escaping is intentionally outside this
  contract;
- Unicode escape strings or identifiers spelled `U&'...'` or `U&"..."`;
- NUL bytes or invalid UTF-8;
- more statements than the per-file bound;
- statement bytes after the final top-level semicolon that do not form a
  comment, whitespace, or another statement.

Each accepted statement carries:

```text
ordinal   1-based position in the file
line      1-based source line of the first token
text      exact statement bytes, excluding surrounding delimiter semicolons
```

The engine may retain statement bytes only in memory for execution. They are
not copied into reports or errors.

Empty statements are not executed. A migration containing comments but no
statements is rejected. The lexer must treat semicolons inside strings,
comments, quoted identifiers, and dollar-quoted bodies as content, not as
statement boundaries.

## Explicit transaction policy

An ordinary migration is one PostgreSQL transaction:

1. `BEGIN`;
2. each lexed statement is sent individually in file order;
3. the tracking row is inserted in the same transaction;
4. one `COMMIT` is issued at the end.

The engine never concatenates statements into one driver call. This preserves
per-statement line attribution and avoids driver-specific multi-statement
behavior.

The following top-level forms are rejected with `UNSUPPORTED_SQL` before any
file begins:

- `BEGIN` / `START TRANSACTION`;
- `COMMIT` / `END`;
- `ROLLBACK` / `ABORT`;
- `SAVEPOINT`, `RELEASE`, `RELEASE SAVEPOINT`;
- `PREPARE TRANSACTION`;
- `COMMIT PREPARED` / `ROLLBACK PREPARED`;
- `SET TRANSACTION`;
- `SET SESSION AUTHORIZATION` and `SET ROLE`, because authority changes
  inside an ordinary migration would make the applied checksum misleading.

Detection is token-based. It does not inspect text inside strings, comments,
quoted identifiers, or function bodies, so `CREATE FUNCTION` bodies may
contain words such as `BEGIN` and `END`.

### Required non-transactional escape hatch

Some PostgreSQL statements cannot run inside a normal transaction and some of
those are required by safe expansion migrations. M6a therefore recognizes one
exact file directive:

```text
-- skewdeploy: nontransactional
```

The directive must be the first non-empty line of the file. It applies to the
whole file, never to an individual statement. Without it, recognized
non-transactional statements are rejected before execution:

- `CREATE INDEX CONCURRENTLY`;
- `REINDEX CONCURRENTLY`;
- `ALTER TYPE ... ADD VALUE`;
- `VACUUM` and `VACUUM ANALYZE`;
- `CREATE DATABASE` and `DROP DATABASE`;
- `CLUSTER` and `REINDEX` when PostgreSQL rejects them in an explicit
  transaction.

When the directive is present:

1. the engine does not open an explicit transaction;
2. it executes statements sequentially;
3. it inserts the tracking row only after every statement succeeds;
4. failure is reported as `PARTIAL_OR_UNKNOWN`, with the number of statements
   known to have started/completed;
5. it never claims that earlier statements were rolled back;
6. it never automatically retries or rewrites the file.

The directive is intentionally not inferred from statement shape. It is an
explicit assertion by the migration author. Unknown `skewdeploy:` directives
are rejected. A migration that needs mixed transactional and non-transactional
semantics must be split into separate files.

## Tracking table and history

The applied migration table is fixed and lives in the migrator's target
database:

```sql
CREATE SCHEMA IF NOT EXISTS skewdeploy;

CREATE TABLE IF NOT EXISTS skewdeploy.schema_migrations (
    version         bigint       NOT NULL PRIMARY KEY,
    name            text         NOT NULL,
    sha256          char(64)     NOT NULL,
    statement_count integer      NOT NULL CHECK (statement_count >= 1),
    mode            text         NOT NULL CHECK (mode IN ('transactional', 'nontransactional')),
    applied_at      timestamptz  NOT NULL DEFAULT now()
);
```

The engine creates the schema/table if absent. If the schema or table exists,
it must match this shape exactly and remain owned by the migrator. Missing or
mismatched columns, table ownership by another role, a different checksum type,
or rows with invalid versions/checksums are `TRACKING_FAILED`; the engine does
not alter or repair an incompatible schema.

The database user is the migrator. It must not grant application roles write
access to `skewdeploy.schema_migrations`.

`sha256` is the lowercase hexadecimal digest of the exact file bytes. `name` is
the validated base name, without a path. `statement_count` is the number of
statements actually executed successfully. `applied_at` is diagnostic only.

### Locking

Before reading tracking state, the engine takes a PostgreSQL session advisory
lock using a constant built from the ASCII bytes of
`skewdeploy.schema-migrations`. The key is not derived from a path, run ID,
repository name, or credential.

The lock is held for the whole preflight and apply operation on one pooled
connection. It prevents two concurrent applications from both observing the
pre-migration tracking state and both applying the same files. The session is
closed on every exit, releasing the lock even if the caller's context is
cancelled.

Lock acquisition participates in the operation deadline. Lock wait is not an
authorization failure and is never treated as a lost claim.

### Complete-set preflight

Before any pending migration executes:

1. Load every row in `skewdeploy.schema_migrations`.
2. Validate all rows against the table invariants.
3. Normalize and validate the discovered set.
4. Compare both sets completely.

The comparison rules are:

| State | Required result |
|---|---|
| File absent from table | pending |
| File present with identical checksum, name, statement count, and mode | `ALREADY_APPLIED`, skip |
| Same version, any tracked field changed | `DRIFT` |
| Applied file absent from the directory | `DRIFT` |
| Pending file whose version is below an already-applied version | `OUT_OF_ORDER` |
| Duplicate normalized version | `DISCOVERY_FAILED` |
| Empty migration directory | `DISCOVERY_FAILED` |

`OUT_OF_ORDER` is not inferred merely because a version is lower than the
maximum applied version; it is the same rule applied to any pending file that
would insert a lower version after a higher one. Thus reapplying a complete
history succeeds, while adding an old migration to a newer database fails.

Drift is checked before the first pending statement. No statement from any
file is executed if any earlier or later discovered file fails preflight. This
prevents a later failure from leaving an inconsistent set chosen by directory
enumeration order.

### Apply and tracking atomicity

For each pending transactional file:

1. Begin the file transaction.
2. Re-open and re-hash the file immediately before execution.
3. Execute statements in ordinal order.
4. Insert its tracking row in that same transaction.
5. Commit once.

If step 2 detects a change, no statements from that file have run and the
error is `SOURCE_CHANGED`.

If a statement fails, rollback is attempted with a short detached context so
caller cancellation does not suppress cleanup. The failed file contributes no
tracking row and no surviving effects in the ordinary transactional case.

For a non-transactional file, steps 1, 5, and rollback do not apply. The
tracking row is inserted after the last statement. A failure means the actual
state must be inspected before retry; the engine reports completed statement
count and `PARTIAL_OR_UNKNOWN`, not success and not rollback.

## Idempotence, commit ambiguity, and retries

An unchanged directory applied twice is a no-op the second time. It does not
re-hash into a different order, re-execute files, or rewrite tracking rows.

A connection loss after `COMMIT` has been sent but before its result is known
is `COMMIT_STATUS_UNKNOWN`, not `APPLY_FAILED` and never success. The caller
must inspect the tracking table and application state before retrying. The
engine does not infer success from a subsequent query, because a missing row
cannot prove whether commit or rollback won the race.

Likewise, a missing tracking row after a non-transactional file failed is not
evidence that no statements ran. M6a does not provide automatic resume or
reconciliation for that case.

Retrying after a proven `ROLLED_BACK` failure is allowed. Retrying after
`COMMIT_STATUS_UNKNOWN` or `PARTIAL_OR_UNKNOWN` requires operator action or a
future explicit repair ADR.

## In-memory result and error contract

The engine returns an in-memory result with schema version
`skewdeploy.migrations.v1`. It contains only bounded, non-secret facts:

```text
schemaVersion
runID
mode
startedAt
completedAt
complete
entries[] {
  version
  name
  sha256
  mode
  statementCount
  status                 COMPLETED | ALREADY_APPLIED | ROLLED_BACK | PARTIAL_OR_UNKNOWN | NOT_STARTED
}
```

`runID` is validated with the same contract as domain run identifiers.
`name` is the bounded base name, never an absolute path. `complete` is true
only when every discovered file is either already applied or newly applied and
all tracking rows were committed. A returned error always means the overall
operation did not complete successfully, even if some earlier files committed.

The error vocabulary is package-owned:

```text
INVALID_REQUEST
DISCOVERY_FAILED
SOURCE_CHANGED
UNSUPPORTED_SQL
DRIFT
OUT_OF_ORDER
TRACKING_FAILED
APPLY_FAILED
ROLLBACK_FAILED
COMMIT_STATUS_UNKNOWN
TIMEOUT
CANCELLED
INTERNAL
```

Errors may carry SQLSTATE as a separate structured field. SQLSTATE is never
interpreted as a compatibility result. Every error carries a fixed safe
detail string code and an operation name. Raw driver messages, SQL text,
bound values, DSNs, server-side paths, and bound parameter values are never
copied into the public rendering. `errors.As` can retrieve the package error;
`Unwrap` preserves the cause for internal classification, but no caller may
log or render it directly without the package's redaction rules.

Context cancellation and deadline exceeded are classified before driver text
until a commit has been issued: `CANCELLED` and `TIMEOUT` outrank
`APPLY_FAILED`. Once commit has begun, an ambiguous result is
`COMMIT_STATUS_UNKNOWN`; it does not fall back to success, timeout, or
rollback. A rollback failure joins the original cause as `ROLLBACK_FAILED`.

## Security and logging

Migration files are untrusted input, including when the repository came from a
trusted author. This contract therefore applies:

- never interpolate migration text into an error, log, metric label, or report;
- never put DSNs or passwords in any public field;
- never use a migration path, version, or name as a filesystem path after it
  has been accepted—base names only;
- never include raw PostgreSQL messages in test failure output;
- bind parameters only for values the engine creates, never by concatenating
  migration text;
- use least-privilege `db_migrator`; `app_runtime` is never accepted as an
  `Apply` credential;
- treat all statement counts, names, and checksums as metadata, not secrets;
  still bound and sanitize their rendering at the API boundary.

M6a does not persist this result. A later durability step must decide where a
sanitized copy lives; until then, callers receive the in-memory value and own
its lifecycle.

## Sequencing and API shape

The implementation is intentionally split:

1. **M6a-1 discovery and lexer:** file discovery, validation, hashing,
   statement parsing, source positions, and pure unit tests. No database.
2. **M6a-2 apply engine:** database sessions, advisory lock, tracking-table
   setup, preflight, transaction handling, rollback, reports, and fakes.
3. **M6a-3 real-PostgreSQL gate:** one integration lifecycle per concern, with
   apply, reapply, drift, transactional rollback, and non-transactional
   directive fixtures. Register the suite in the CI real-Docker and repeated
   daemon-backed steps.
4. **M6a closure:** PLAN/README/ADR as-built section only after the gate is
   green and merged.

The intended public surface is deliberately small:

```text
Discover(dir) -> Discovery
Apply(ctx, database.DSN, dir, ApplyOptions) -> (Report, error)
```

The exact Go names may change during implementation, but the semantic phases
and safety properties above may not. No caller may execute discovery and apply
as one unreviewable hidden operation without the re-hash boundary.

## Rejected alternatives

### Naive semicolon splitting

Rejected because it corrupts dollar-quoted bodies, comments, strings, and
quoted identifiers. It is not a fallback for difficult files.

### Multi-statement driver calls

Rejected because they obscure statement boundaries and make failures appear as
one opaque blob. Statements remain individual calls.

### One transaction around every migration file sequence

Rejected because a late failure would roll back earlier files that callers may
reasonably expect to remain applied, and because long transactions hold locks
across the entire set. The atomic unit is one ordinary file.

### Caller-controlled transaction statements

Rejected because an ordinary file must own exactly one transaction. The only
explicit exception is the whole-file non-transactional directive.

### Silent drift repair

Rejected because changing a file after it is applied invalidates the meaning
of its recorded checksum. Adopting it as "new truth" would hide repository
rewrites and break reproducibility.

### Storing migration SQL in tracking metadata

Rejected because it creates a second copy of potentially secret or hostile SQL
and makes checksum verification bypassable. The tracking row stores only the
identity needed to detect reuse or drift.

### Inferring non-transactional mode from statement shape

Rejected because it silently changes atomicity. The author must opt in with a
fixed directive, and the failure mode remains visible in the tracking row.

### Down migrations and reversible ledgers

Rejected for M6a. Rollback of one failed file is mandatory; arbitrary reversal
of committed history is a separate, unsafe product decision.

### Persisting the report in M6a

Rejected because no consumer exists yet. M6b will decide whether migration
evidence belongs in cell evidence or a separate artifact, and will version it
together with that contract.

### Running migrations as `app_runtime`

Rejected because the application identity must not gain DDL authority. The
migrator is the only accepted credential.

## Consequences

- M6b can invoke a deterministic apply phase and distinguish preflight,
  execution, rollback, and commit-ambiguity failures from compatibility
  evidence.
- CI can falsify safety properties without relying on prose documentation.
- A migration directory change after discovery is detected at execution, not
  merely by trusting the earlier scan.
- The tracking schema becomes part of the migrated database and travels with
  template clones. Cloned cells therefore carry the same migration frontier.
- Future M8 adapters may emit these files, but may not bypass the engine or
  rewrite the tracking table.

## Verification plan

M6a is not complete until all of these are green:

- pure Go unit tests for discovery bounds, grammar, ordering, lexer states,
  source positions, directives, and failure mapping;
- fake-backed tests for preflight drift, out-of-order history, reapply,
  transactional rollback, tracking-row atomicity, advisory-lock behavior,
  commit ambiguity, and error rendering;
- a Linux real-PostgreSQL integration in CI for apply, reapply, drift, and
  rollback;
- `-count=5` execution of both real-Docker and repeated daemon-backed suites;
- `go test ./... -race -count=1` on Linux CI;
- architecture guards proving package direction, no `run` import in
  production, and justified integration skips;
- `golangci-lint`, `govulncheck`, Linux amd64/arm64 builds, gitleaks, and
  `git diff --check`.

Local Windows results, if any, are supporting evidence only; Linux CI remains
the authority for Docker and race behavior.
