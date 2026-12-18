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

The trust boundary is explicit. Migration files are treated as untrusted for
path handling, hashing, rendering, logging, and evidence: no migration text,
path, or bound value may cross those boundaries raw. Migration SQL itself,
however, executes as `db_migrator`, which owns the tracking table it writes.
The tracking table therefore detects accidental history edits and supports
cooperative idempotency; it is **not** a security boundary against migration
SQL that deliberately attacks its own database. A hostile migration can
delete or rewrite tracking rows, alter the tracking schema, or change other
database state, because that is what the migrator role is allowed to do. This
ADR does not attempt to contain malicious migration SQL; it guarantees that
accidental drift, ambiguous outcomes, and infrastructure failures are never
reported as success. Migrations that must run with less authority than
`db_migrator` are out of scope for M6a.

## Decision

Create `internal/migrations`, a Linux-hosted database migration engine for
flat, raw PostgreSQL migration files.

The engine has five explicit phases:

1. **Discover** the direct children of one migration directory, validate their
   names and bounds, and fingerprint their exact bytes.
2. **Parse** each accepted file with a PostgreSQL-aware lexer that preserves
   statement order and source positions.
3. **Connect and verify identity**: open one dedicated session, confirm it is
   `db_migrator` on the run database, and take the session advisory lock.
4. **Preflight** the complete discovered set against one tracking table.
5. **Apply** pending files in numeric order, one bounded transaction per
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
  Migration statements are executed through the driver's simple-protocol
  path so arbitrary DDL is never forced through prepared-statement describe
  cycles; no parameter is ever bound into a migration statement. Bound
  parameters are used only for values the engine itself creates, such as
  tracking-table inserts.

The package is a library. It does not decide when a file should run relative
to a matrix, seed phase, or lock probe; those are later orchestration concerns.

## Discovery contract

### Directory selection and path safety

The caller supplies one migration directory, and `Apply` requires it to be an
immutable snapshot for the duration of the operation — for example, the
isolated snapshot M0B already produces. The engine examines only direct
children and never follows a subdirectory. It opens the root with `os.Root`
so every file access remains beneath the selected directory.

Directory membership is not re-scanned after discovery, and the engine does
not detect files added to the directory after the snapshot was taken. That
is the caller's contract: whoever passes a mutable directory violates the
snapshot precondition, and the engine's re-hashing (below) then detects
changes to the discovered files only. Callers that cannot guarantee an
immutable snapshot must materialize one before calling `Apply`.

The following inputs are rejected before any database connection:

- an empty, missing, unreadable, or non-directory path;
- an absolute path presented as a file identifier;
- a base name longer than 255 bytes;
- spaces, NULs, controls, or path separators inside an individual file name;
- symlinks, fifos, sockets, devices, and other non-regular files;
- a file whose open-time device/inode/size identity changes during reading;
- files whose names fail the grammar below;
- duplicate normalized versions;
- more than 256 accepted files;
- more than 1 MiB in one file;
- more than 16 MiB across the migration set;
- more than 1024 executable statements in one file.

Every entry in the directory that does not match the file grammar is rejected,
including documentation files such as `README.md`. This is intentional: the
migration directory must contain only migration files, and the engine does not
silently ignore entries it does not recognize.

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

Before a file's transaction is opened, the engine opens the file again under
the same root, reads at most the per-file bound again, verifies regular-file
identity as far as the platform can establish it, and recomputes SHA-256. The
bytes hashed at this point are the bytes sent to PostgreSQL. Revalidation
happens before `BEGIN`, never after it: a `SOURCE_CHANGED` failure aborts
before any transaction exists, so revalidation cannot leave a half-open
transaction behind.

If the file disappeared, changed size, changed digest, or fails to decode as
strict UTF-8, the engine returns `SOURCE_CHANGED` and executes nothing from
that file. It never executes a different file under a previously discovered
checksum.

Re-hashing detects changes to the files that were discovered. It does not and
cannot detect files added to the directory after discovery; that case is
excluded by the immutable-snapshot precondition above, not by the re-hash. The
engine does not claim protection against a caller that mutates the directory
during `Apply`.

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

Keyword and marker recognition is case-insensitive ASCII where PostgreSQL is
case-insensitive: `E'...'` vs `e'...'`, `U&'...'` vs `u&'...'`, and the
keywords named in the transaction policy and non-transactional directive are
matched regardless of case. The directive marker itself
(`-- skewdeploy: nontransactional`) is matched exactly as written; only the
surrounding SQL keyword recognition is case-insensitive.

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
4. failure is reported as `PARTIAL_OR_UNKNOWN`, with the entry's
   `acknowledgedCount` set to the number of statements the driver reported as
   succeeded. The failing statement's effect is unknown — the driver returned
   an error, not a disposition — and no count implies the failing statement
   did or did not take effect;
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
    version         bigint       NOT NULL PRIMARY KEY CHECK (version >= 0),
    name            text         NOT NULL CHECK (char_length(name) BETWEEN 1 AND 255),
    sha256          char(64)     NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    statement_count integer      NOT NULL CHECK (statement_count >= 1),
    mode            text         NOT NULL CHECK (mode IN ('transactional', 'nontransactional')),
    applied_at      timestamptz  NOT NULL DEFAULT now()
);
```

The engine creates the schema/table if absent. If the schema or table exists,
it must match this shape exactly — columns, types, constraints, and ownership —
and remain owned by the migrator. Missing or mismatched columns or constraints,
table or schema ownership by another role, a non-bigint checksum column, or rows
violating the column constraints are `TRACKING_FAILED`; the engine does not
alter or repair an incompatible schema. `char(64)` plus the regular-expression
check pin `sha256` to lowercase hexadecimal digests.

The database user is the migrator. It must not grant application roles write
access to `skewdeploy.schema_migrations`.

Tracking-table reads are bounded. Discovery accepts at most 256 files, but the
table legitimately holds the database's whole migration history, so the read
bound is separate: `maxTrackingRows` is a fixed constant of 10000. The engine
first checks `SELECT count(*)` against that bound and then reads at most
`maxTrackingRows + 1` rows with an explicit `LIMIT`; an overflow in either
check is `TRACKING_FAILED`, never an unbounded allocation. Each returned row is
validated in Go as well (nonnegative version, name length at most 255 bytes,
lowercase 64-character hexadecimal checksum, mode enum) so a hostile or
corrupted table cannot smuggle unbounded or malformed values into memory.
Rows that fail validation are `TRACKING_FAILED`, not skipped.

`sha256` is the lowercase hexadecimal digest of the exact file bytes. `name` is
the full validated base name, including the `.sql` extension, never a path.
`statement_count` is the number of lexer-emitted statements in the file, and it
is written only when every one of those statements succeeded; a committed row
therefore always means a complete file. `applied_at` is diagnostic only.

### Identity verification

Immediately after opening the SQL connection and before creating the schema,
touching tracking state, or running any migration statement, the engine runs:

```sql
SELECT current_user, current_database();
```

The result must be exactly `database.RoleMigrator` and
`database.DatabaseName`. Any other pair — including a valid `app_runtime`
session, a migrator session pointed at a different database, or a superuser
session — fails with `IDENTITY_MISMATCH` before any other database action.
`database.DSN` is an opaque secret wrapper; the engine never infers identity
from the DSN string, only from the server's own report. A real-PostgreSQL test
must prove that the application DSN is refused before any migration statement
executes.

### Locking

Before reading tracking state, the engine takes a PostgreSQL session advisory
lock on a fixed key derived as follows: take the first 8 bytes of
`SHA-256("skewdeploy.schema-migrations")` (the ASCII bytes of that literal),
interpret them as a big-endian signed 64-bit integer, and use that value as the
`bigint` argument to `pg_advisory_lock`. The derivation is pinned so that
separate processes and future implementations agree on the key. It is not
derived from a path, run ID, repository name, or credential.

The lock is held for the whole preflight and apply operation on one dedicated
single-connection pool. It prevents two concurrent applications from both
observing the pre-migration tracking state and both applying the same files.

Lock acquisition participates in the operation deadline (see "Operation
deadline and cleanup"). Lock wait is not an authorization failure and is never
treated as a lost claim.

### Operation deadline and cleanup

`ApplyOptions` requires a positive `Timeout`. If the caller's context already
carries an earlier deadline, that earlier deadline wins; otherwise the engine
derives its own timeout context from `Timeout`. `Apply` called with a
non-positive `Timeout` fails with `INVALID_REQUEST` before any database
activity. A nil-timeout caller context is therefore never a source of
unbounded waiting: every database operation this engine issues carries a
deadline.

What the deadline bounds, honestly:

- identity verification, advisory-lock acquisition, preflight reads, tracking
  inserts, statements, and `COMMIT` are all issued with the deadline context;
  canceling the context surfaces `CANCELLED` or `TIMEOUT` as classified.
- `database/sql.Tx.Rollback()` accepts no context. On a failure that is not a
  commit attempt, the engine calls `Rollback()` exactly once. That call is not
  time-bounded by the standard library, and the engine does not pretend
  otherwise; a rollback error is not swallowed: it joins the failure as
  `ROLLBACK_FAILED`.
- The migration session uses a dedicated single-connection pool that is closed
  on every exit path. `DB.Close` waits for queries already started on the
  server, so cleanup waits on server behavior for an in-flight statement and is
  not an independent timeout guarantee. If closing the pool fails and no
  earlier failure exists, the error is `INTERNAL`; otherwise the close failure
  is recorded as a diagnostic attribute on the primary failure.
- A server-side statement that ignores cancellation, or a rollback that
  blocks, is not interrupted by the deadline. The deadline guarantees the
  engine stops *issuing* work and reports a classified failure; it does not
  guarantee the server stops executing.

Tests for lock-wait timeout, statement cancellation, rollback failure, and
cleanup behavior must use fakes and synchronization, never wall-clock sleeps.

### Complete-set preflight

Before any pending migration executes:

1. Load rows from `skewdeploy.schema_migrations` using the bounded read
   defined above (count check, then `LIMIT maxTrackingRows + 1`).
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

For each pending transactional file, in order:

1. Re-open and re-hash the file under the same root, before any transaction
   is opened for it.
2. Begin the file transaction.
3. Execute statements in ordinal order.
4. Insert its tracking row in that same transaction.
5. Commit once.

If step 1 detects a change, no transaction exists yet for that file, no
statement from it has run, and the error is `SOURCE_CHANGED`. Earlier files in
the same invocation that already committed remain committed; later files are
never opened. The report shows the changed file and every later file as
`NOT_STARTED`, with the error carrying `SOURCE_CHANGED`.

If a statement fails, the engine calls `Rollback()` once. The rollback call is
not context-bounded (see "Operation deadline and cleanup"); its error, if any,
joins the failure as `ROLLBACK_FAILED`. The failed file contributes no tracking
row and no surviving effects in the ordinary transactional case.

For a non-transactional file, steps 2 and 5 and the rollback do not apply;
step 1 (re-hash before execution) applies unchanged. The tracking row is
inserted after the last statement. A failure means the actual state must be
inspected before retry; the engine reports `acknowledgedCount` — the
statements the driver acknowledged as succeeded — and `PARTIAL_OR_UNKNOWN`,
not success and not rollback. The failing statement's effect is unknown.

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
startedAt
completedAt
complete
entries[] {
  version
  name
  sha256
  mode
  statementCount
  acknowledgedCount
  status                 COMPLETED | ALREADY_APPLIED | ROLLED_BACK |
                         PARTIAL_OR_UNKNOWN | COMMIT_STATUS_UNKNOWN |
                         NOT_STARTED
}
```

There is deliberately no top-level `mode`: a mixed migration set has no single
mode, and per-entry `mode` already carries it.

Field semantics:

- `runID` is validated with the same contract as domain run identifiers; a
  failure is `INVALID_REQUEST`.
- `name` is the full base name of the file, including the `.sql` extension
  (e.g. `001_initial.sql`), never a path.
- `version`, `name`, `sha256`, `mode`, and `statementCount` describe the file
  as discovered, not as applied. `statementCount` is the number of
  lexer-emitted statements in the file.
- `acknowledgedCount` is the number of statements whose driver call returned
  success, counted in execution order. It equals `statementCount` for
  `COMPLETED` entries. For `PARTIAL_OR_UNKNOWN` it is the succeeded prefix
  before the failure; the failing statement is never counted. For
  `ROLLED_BACK` it records what the driver acknowledged before the rollback
  discarded those effects. For `NOT_STARTED` it is zero.
- `startedAt` is set from the injected clock when `Apply` begins, before
  discovery. `completedAt` is set when the returned values are finalized, on
  success and on failure alike. Tests inject the clock; production defaults
  to `time.Now`.
- `complete` is true only when every discovered file is either already applied
  or newly applied and all tracking rows were committed. A returned error
  always means the overall operation did not complete successfully, even if
  some earlier files committed, and `complete` is then false.
- The report is always returned, never nil. If discovery itself fails,
  `entries` is empty and the error is `DISCOVERY_FAILED`; otherwise the
  report contains one entry per discovered file, in version order, and no
  file is ever omitted from the entries slice.

Deterministic per-entry status mapping:

| Situation | Entry status |
|---|---|
| File applied by this invocation, tracking row committed | `COMPLETED` |
| File already applied with identical tracked fields, skipped | `ALREADY_APPLIED` |
| Transactional file failed; rollback succeeded or was attempted and succeeded | `ROLLED_BACK` |
| Non-transactional file failed after some statements were acknowledged | `PARTIAL_OR_UNKNOWN` |
| Commit issued; outcome unknown | `COMMIT_STATUS_UNKNOWN` |
| File never opened or never reached execution (earlier failure, preflight rejection, `SOURCE_CHANGED`) | `NOT_STARTED` |

On preflight failure (`DRIFT`, `OUT_OF_ORDER`, `TRACKING_FAILED`), no file is
executed and every entry is `NOT_STARTED`. On a mid-apply failure, earlier
files keep their actual outcome, the failing file takes its mapped status,
and all later files are `NOT_STARTED`.

The error vocabulary is package-owned:

```text
INVALID_REQUEST
IDENTITY_MISMATCH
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

Every package error carries these structured fields, populated as far as the
context allows:

```text
version          the migration version, when a specific file is involved
name             the file base name, when a specific file is involved
statementOrdinal the 1-based ordinal, when a specific statement is involved
line             the 1-based source line, when a specific statement is involved
sqlState         the five-character SQLSTATE, whenever PostgreSQL supplied one
```

Rules:

- `version` and `name` are populated whenever the failure involves a specific
  file, including discovery and re-hash failures.
- `statementOrdinal` and `line` are populated whenever the failure involves a
  specific statement.
- `sqlState` is populated whenever PostgreSQL supplied one; it is never
  invented from driver prose.
- None of these fields ever contains SQL text, bound values, driver prose,
  DSNs, server paths, or credentials.
- SQLSTATE is never interpreted as a compatibility result.
- Every error carries a fixed safe detail string code and an operation name.
  Raw driver messages, SQL text, bound values, DSNs, server-side paths, and
  bound parameter values are never copied into the public rendering.
  `errors.As` can retrieve the package error; `Unwrap` preserves the cause
  for internal classification, but no caller may log or render it directly
  without the package's redaction rules.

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
  `Apply` credential, and the engine verifies the session identity itself
  (see "Identity verification") rather than trusting the caller's claim;
- remember that migration SQL runs as `db_migrator` and can by construction
  rewrite or delete tracking rows; the tracking table detects accidental
  drift and supports cooperative idempotency, never malicious SQL;
- treat all statement counts, names, and checksums as metadata, not secrets;
  still bound and sanitize their rendering at the API boundary.

M6a does not persist this result. A later durability step must decide where a
sanitized copy lives; until then, callers receive the in-memory value and own
its lifecycle.

## Sequencing and API shape

The implementation is intentionally split:

1. **M6a-1 discovery and lexer:** file discovery, validation, hashing,
   statement parsing, source positions, and pure unit tests. No database.
2. **M6a-2 apply engine:** database sessions, identity verification,
   advisory lock, tracking-table setup, bounded preflight, transaction
   handling, deadline/cleanup behavior, reports, and fakes.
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

ApplyOptions {
  Timeout time.Duration   // required, positive; earlier caller-context deadline wins
  Now     func() time.Time // injected clock; nil defaults to time.Now
}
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
- A change to a discovered file after discovery is detected at execution,
  before that file's transaction opens. Changes to the directory's membership,
  such as newly added files, are not detectable by re-hashing and are excluded
  by the immutable-snapshot precondition on `Apply`.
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
  commit ambiguity, error rendering, and report status mapping (including
  mixed transactional/non-transactional sets, preflight failure entries, and
  injected-clock timestamps);
- fake-backed tests for the operation deadline: lock-wait timeout, statement
  cancellation, rollback failure joined as `ROLLBACK_FAILED`, commit issued at
  the deadline edge, and cleanup/close behavior — all with synchronization,
  never wall-clock sleeps;
- fake-backed tests for bounded tracking reads: row-count overflow classified
  as `TRACKING_FAILED`, malformed rows (bad checksum shape, negative version,
  oversized name, unknown mode), and tracking-table shape mismatch;
- fake-backed tests proving identity verification runs before any migration
  statement or tracking-schema action, and that an `app_runtime` DSN is
  refused with `IDENTITY_MISMATCH`;
- a Linux real-PostgreSQL integration in CI for apply, reapply, drift,
  rollback, identity refusal of the application DSN, and bounded tracking-read
  fixtures;
- `-count=5` execution of both real-Docker and repeated daemon-backed suites;
- `go test ./... -race -count=1` on Linux CI;
- architecture guards proving package direction, no `run` import in
  production, and justified integration skips;
- `golangci-lint`, `govulncheck`, Linux amd64/arm64 builds, gitleaks, and
  `git diff --check`.

Local Windows results, if any, are supporting evidence only; Linux CI remains
the authority for Docker and race behavior.
