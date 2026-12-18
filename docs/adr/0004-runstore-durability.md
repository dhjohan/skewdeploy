# ADR 0004 — Durable run store primitives

- Status: accepted for the M1 PR 2 deliverable
- Date: 2026-12-10

## Context

M1 PR 1 froze the pure run contracts. PR 2 turns those contracts into durable
files: one atomically replaced run record and one append-only, bounded event
ledger per run, guarded by a per-run lock.

The store must survive a crashed process and a concurrent second process
without ever presenting a partial record, an escaped path, or a silently
discarded corruption event as success. It adds no run manager, no lease, and
no shutdown path; it is a primitives layer for M1 PR 3-5.

## Decision

### Package boundary

`internal/runstore` is the only package permitted to create, atomically
replace, or remove durable run state files. It never mutates the target
repository, never executes a process, and never renders a host path or a
credential in an error.

### Layout

```text
<state-root>/
└── runs/
    └── <run-id>/
        ├── run.json
        ├── events.jsonl
        ├── events.previous.jsonl
        └── lock/
```

Run identifiers are validated by `domain.NormalizeRunID`. Internal names are
constants; callers cannot select them. Every access below the state root goes
through an `os.Root`. Run directories and state files that are symlinks are
rejected, as are non-directory run paths and non-regular state files.

### State-root containment

`ValidateStateRoot` resolves both the state root and the repository root to
absolute, symlink-resolved form and rejects a state root equal to or beneath
the repository root. A state root that is a parent of the repository is
allowed. A comparison that cannot be resolved fails closed, except for paths
on different Windows volumes, which genuinely cannot contain each other.

### Permissions

Directories `0700`, files `0600`. Mode bits are asserted by tests on platforms
that enforce them; Linux CI is authoritative and Windows asserts creation
success rather than bits.

### Atomic record writes

`run.json` is replaced by same-directory rename of a store-owned
`.skewdeploy-<hex>.tmp` file:

1. Create the temp file with `O_CREATE|O_EXCL` and mode `0600`.
2. Write the full payload and verify the byte count.
3. `Sync` the temp file, then close it, propagating close errors.
4. Rename the temp file onto `run.json` in the same directory.
5. Sync the containing directory on POSIX.

Replacement is never implemented as remove-then-rename, because that creates a
window in which no durable record exists. If a rename cannot replace the
destination safely, the write fails and reports the error; there is no
destructive fallback. On failure only the temp file created by that attempt is
removed, so unrelated files are never touched.

### Record reads

Reads are bounded and strict. A genuine absence is `RECORD_NOT_FOUND`. A
document that is empty, truncated, malformed, carries trailing content, uses
unknown fields, or whose top-level value is not a JSON object is corruption:
`null`, arrays, and scalars decode successfully into zero-value structs, so
they are rejected before validation ever runs. A decoded record is validated
with `domain.ValidateRunRecord` and must match the requested run id; a
read-time validation failure is classified as `INVALID_RECORD` even when the
underlying domain kind is `INVALID_RUN_ID`, because durable state that fails
validation is corrupt rather than caller input. A zero-value record is never
returned with a nil error.

### Transactional mutation

`Store.Mutate(ctx, runID, fn)` runs `fn` while the per-run lock is held and is
the only way to compose more than one durable write atomically. The public
methods each acquire and release the lock themselves, so two calls cannot
span a critical section, and calling them from `fn` deadlocks on the
in-process token.

Mutate guarantees an atomic critical section, not a rollback: each write is
atomic, no other process can interleave a partial group, and a write that
completed stays durable when a later step fails, because each durable write
is a completed rename. A caller that needs "both or neither" reads the
current record first and writes it back if a later step fails.

`RunLock` is not reentrant. Go cannot attribute a blocked acquisition to a
caller, so a re-entrant call deadlocks rather than erroring; every public
method takes a `context.Context` so the wait can be cancelled. `fn` must not
close run resources: a cleanup failure under the lock would block the state
machine instead of reaching a terminal outcome.

### Bounded ledger reads

The append path derives its view of the ledger from bounded head and tail
reads, so appending is O(1) in the size of the ledger instead of O(n) in the
number of retained events. Two files are read at most `maxEventBytes + 2`
bytes each, which always contains a legal first and last line.

`parseLedgerLine` is the single definition of an acceptable ledger line and
is shared by the read path and the bounded readers, so the append path cannot
accept a shape `ReadEvents` would reject. The head and tail lines are also
validated against the full domain contract, so a zero sequence, an unknown
type, or an unredacted line at either end fails the append.

The trade-off is documented rather than hidden: the append path validates the
first and last line of each file and not their interior, while `ReadEvents`
parses and strictly validates every retained line and fails closed. Corrupt
bytes in the middle are therefore still detected on every read and on any
append that rotates, and a batch of appends no longer pays O(n) to validate
unaffected history each time.

Rotation is keyed on `ActiveCount`, derived from the first and last
sequences, so it triggers at exactly the same boundary as a full parse. The
previous ledger must end exactly one sequence below the active ledger's first
entry, or the append is refused.

### Creation and the record-first invariant

`Store.CreateRun` is the only entry point that creates durable run state, and
it rejects a run that already has a record with `RUN_EXISTS`, so a duplicated
create can never overwrite a live run.

An event is a fact about a run, so the record is a precondition for every other
durable write. `AppendEvent` acquires the run lock in non-creating mode and
`RunTx.AppendEvent` requires the record, so appending to a run that was never
created returns `RECORD_NOT_FOUND` instead of silently creating a run
directory for a typo'd or never-created identifier.

The record-existence check is a bounded stat, not a decode, so the heartbeat
path does not pay a record parse per append. A present but zero-length
`run.json` is `INVALID_RECORD`, not "absent": a torn create must not make a
live run look non-existent.

### Event ledger

`events.jsonl` is append-only:

- Each line is one JSON object plus exactly one newline, bounded per line, and
  carries `Redacted = true`.
- The sequence is contiguous and continues across rotation.
- Appends atomically create the active file with
  `O_APPEND|O_CREATE|O_EXCL|O_WRONLY`, or open an existing file with
  `O_APPEND|O_WRONLY`. They verify the full write, `Sync`, and close before
  reporting success. Creating the file also syncs the run directory before
  success, so the new directory entry is durable on POSIX; appending to an
  existing file does not repeat that entry sync.
- The ledger is bounded by two-file rotation: when the active file reaches
  `domain.MaxEventsPerRun`, it is atomically renamed to
  `events.previous.jsonl`, replacing any older retained file, so retained
  history stays bounded at roughly twice that count. Rotation syncs the run
  directory after the rename; creating the next active file follows the
  creation rule above.
- A failed rotation fails the append and leaves existing files valid; it never
  resets sequence numbering and never reports the log as empty.
- The last sequence is recomputed from the active file, then the previous file,
  so a crash after rotation but before the next append cannot rewind it.
- Before an append is permitted, the previous ledger must end exactly one
  sequence below the active ledger's first entry, so a rolled-back ledger is
  refused rather than quietly resumed.
- A corrupt interior or final line, a missing trailing newline, an empty
  interior line, an unknown field, duplicate keys, two objects on one line,
  CRLF endings, whitespace after the closing brace, a present zero-length
  chunk, a previous ledger that outruns the active one, or an oversized
  line are all classified failures. Readers never silently truncate and never
  return partial success.

`encoding/json` would accept a carriage return and trailing whitespace as
JSON whitespace. The store only ever writes `}\n`, and after a rotation the
active file is absent rather than empty, so those shapes are proof of a
foreign writer, a text-mode transfer, or a tampering attempt instead of a
store artefact.

### Ledger tail repair

An append writes with `O_APPEND` and syncs afterward, so a crash between the
write and the sync leaves an incomplete final line with no trailing newline.
That shape used to wedge the run permanently: reads rejected the file as
truncated, and the bounded tail read rejected every later append, so the only
recovery was to delete the run.

`Store.RepairLedger(ctx, runID)` is the explicit, deterministic recovery:

- The repair runs under the per-run lock and requires the record, so it never
  creates a run and never runs concurrently with an append.
- Only the active ledger can carry a torn tail. Rotation happens before an
  append, and the append path refuses to proceed while the tail is torn, so a
  rotation can never carry a torn tail into `events.previous.jsonl`; a corrupt
  previous file is therefore always fatal.
- A missing final newline is the one repairable shape. The retained prefix is
  validated with `decodeRunLedgers`, the same function `ReadEvents` uses, so a
  successful repair has by construction produced a state the read path
  accepts. Interior corruption, a tampered newline-terminated tail, or a
  broken sequence is fatal and changes no byte.
- The commit is the record path's atomic temp-write, sync, rename, and
  directory-sync sequence. A crash during repair leaves the pre-repair or the
  post-repair state, both valid inputs to a re-run, and a repeated repair on a
  healthy ledger writes nothing at all, which is idempotency down to the byte.
- When no complete line survives, the active file is removed rather than
  truncated to zero, because a present zero-length ledger is itself
  corruption. That covers a crash between `O_CREATE` and the first write.
- Repair is infrastructure, not a run fact: no event is appended, because
  appending would silently shift the retained sequence. The report carries the
  dropped byte count and the last retained sequence, which is the caller's
  resume point.

Reads never repair. The torn bytes belong to an append that was never
acknowledged durable, so dropping them loses no event a caller was told had
landed, and leaving them in place until the explicit repair keeps the crash
visible instead of silently discarding evidence.

### Locking

Two layers:

- In-process, a per-run slot holds one buffered acquisition token. Goroutines
  sharing a `Store` wait on the token, so there is no polling and no sleep;
  context cancellation releases a waiter and leaves the held lock untouched.
- Cross-process, `runs/<run-id>/lock/` is created with atomic `Mkdir` only
  after the in-process slot is held. An existing lock yields `STORE_LOCKED`.

No process id is trusted. `Unlock` removes the cross-process
directory and then returns the token, so a waiter never observes a stale lock
directory; a duplicate `Unlock` is a no-op and can never remove a lock
directory acquired by another holder.

Lock ordering is fixed: acquire, then read/append/write and sync, then
release. Caller resource code never runs while a lock is held.

### Leases, fencing, and stale-lock reclamation

A crashed process leaves its lock directory behind, and a bare `Mkdir` mutex
has no way to tell that from a live holder. Ownership therefore lives in the
record, not in the directory: `domain.Lease{Holder, AcquiredAt,
LastHeartbeatAt, ExpiresAt, Generation}` is stored in `run.json`, and the lock
directory is only the mutex that serializes changes to it.

- `AcquireLease(ctx, runID, holder, ttl)` is the only operation that installs
  or reclaims a lease. A live foreign lease is `LEASE_NOT_OWNED`; no lease or
  an expired one yields generation = previous + 1. Re-acquiring as the same
  live holder is an idempotent no-op, so a retried acquire is safe.
- `Heartbeat(ctx, runID, lease, ttl)` renews expiry and appends
  `LEASE_HEARTBEAT`. It never reclaims: a holder that lost its lease learns it
  here as `STALE_LEASE`, `LEASE_NOT_OWNED`, or `LEASE_EXPIRED` rather than
  writing into a run it no longer owns.
- Every mutating path — `WriteRecord`, `AppendEvent`, `Mutate`,
  `RepairLedger`, and both `RunTx` write methods — passes one guard,
  `fencedWriteGuard(durable, presented, now, op)`. The durable lease must
  match the presented holder **and** generation and be unexpired. An unleased
  run accepts only a nil lease, and a lease the record no longer knows about
  is stale, so a holder cannot keep writing after a release. The generation,
  not the holder string, is the fencing token, which is what makes PID reuse
  after a crash harmless.
- `checkRecordLeaseTransition` additionally stops a record write from
  installing, transferring, or renumbering a lease. Without it a caller could
  mint a new generation by writing a crafted record and bypass the acquire
  path's discipline and audit trail.
- Releasing a started run is the terminal write, not a separate call: the
  domain forbids a lease on a terminal status and requires one on every other
  live status, so the one shutdown path is also the release. `ReleaseLease`
  exists only for a run still in `CREATED`.
- All lease time comes from the store's injected clock, never from a hidden
  `time.Now` in tests and never from a sleep. Fencing reads the record on each
  append, which supersedes the earlier stat-only record check: ownership
  cannot be verified without the stored lease.

**Reclamation.** Only `AcquireLease` may reclaim a stale lock directory. When
`Mkdir` finds the directory present, the durable lease decides: valid means a
live holder and `STORE_LOCKED`; expired or absent means the holder is gone.
The stale directory is renamed aside atomically, then a fresh `Mkdir` decides
the single winner, so two processes that both found the lease expired cannot
both end up holding the run. The moved-aside directory is empty by
construction and its removal is cleanup, never part of the safety argument.

**Reads never wedge behind a crashed run.** `ReadRecord` and `ReadEvents`
honor the lock directory only while the durable lease is valid. With an
expired or absent lease they proceed without it, because a holder must
install a valid lease before it can write, so a lock directory without one is
stale by definition. The bypass never mutates and never steals: the directory
is left in place for `AcquireLease`, and corruption still fails closed. A
live writer can only exist with a valid lease, which is exactly the case that
still takes the lock, so the only new exposure is reading state a crashed
process left behind — which is what makes `inspect` useful on the runs that
need it most.

A slot is discarded once nothing is queued on it: the entry carries a waiter
count, a release with no waiter removes the slot from the map, and a release
with a waiter hands the token back instead. The slot map is therefore bounded
by concurrency, not by the number of runs a long-lived store ever touched.

### Closing the store

`Store.Close(ctx)` shuts the state root down in three ordered steps: reject
new operations, wait for the operations already in flight, then close the root.

- Every public operation admits itself once, under the store mutex, before its
  first filesystem use. `Close` sets `closed` under the same mutex, so no
  admission can start once `Close` has begun; that is what makes waiting on
  the in-flight group safe, and it is why a closed store answers
  `STORE_CLOSED` instead of an unclassified error from a closed root.
- The drain is bounded by `ctx`. A `Close` that times out returns the
  classified context failure and leaves the root open. `closed` is never
  reset, so new work is rejected from the first `Close` onward and a store
  never re-opens; a later `Close` retries the drain and releases the root.
- The root itself is closed exactly once. A `Close` performed concurrently
  with operations, or another `Close`, is still safe, and a duplicate `Close`
  on a drained store is a no-op.
- `WithLock` transfers its admission to the returned handle, so `Close` waits
  for a caller's whole held critical section rather than only for the
  acquisition.

`Close` therefore never cuts a critical section in half, and never leaks a
lock slot: the shutdown path is exercised by hooking the append boundary so
one operation is provably still in flight when `Close` starts waiting.

### Errors

`runstore.Error{Kind, Op, Detail, Err}` wraps exactly one cause, and its
rendered message is bounded, single-line, and redacted. Classification used by
later PRs:

| Condition | Kind |
|---|---|
| Unsafe run id, state root, or symlinked state path | `INVALID_RUN_ID`, `PATH_ESCAPE` |
| Run or run directory absent | `RECORD_NOT_FOUND` |
| Lock directory already exists | `STORE_LOCKED` |
| Write on a run leased to another holder, or with no lease presented | `LEASE_NOT_OWNED` |
| Write with an earlier generation, or a lease the record no longer holds | `STALE_LEASE` |
| Write after the lease's expiry instant | `LEASE_EXPIRED` |
| Malformed lease, non-positive TTL, or a lease change outside `AcquireLease` | `INVALID_LEASE` |
| Acquire, heartbeat, or release on a terminal run | `TERMINAL_IMMUTABLE` |
| Corrupt or malformed durable document, invalid event/log | `INVALID_RECORD` |
| Caller-supplied record that fails validation on write | underlying domain kind |
| Size, line, or event-count bound exceeded | `CAPTURE_LIMIT` |
| Filesystem I/O failure, permission failure, sync/rename/close failure | `STORE_IO_FAILED` |
| Context cancellation or deadline | `CANCELLED`, `TIMEOUT` |
| Operation on a closed store | `STORE_CLOSED` |

Corruption and I/O failure are deliberately distinct kinds: a later reconciler
must act on `INVALID_RECORD` and must never treat an `MALFORMED_OUTPUT` I/O
failure as evidence that a durable document is damaged.

Operation labels are part of the same contract. A failure is labelled with the
public operation the caller invoked, never with the shared helper that
produced it, so helpers take the calling operation as a parameter. No public
method may return an unclassified error.
`TestPublicErrorsAreClassifiedAndLabelled` enforces both rules from outside
the package.

### Fault injection

Unexported no-op hooks (`beforeRename`, `afterRename`, `beforeRotate`,
`afterAppend`) let tests inject failures at durability boundaries without
sleeps. They are nil in a `Store` returned by `Open` and cannot be set through
the public API.

## Failure modes that must fail closed

| Failure | Required behavior |
|---|---|
| Crash during temp write | Old `run.json` remains valid |
| Crash after rename | Readable record is complete old or new JSON |
| Injected pre-rename failure | Error returned, previous record unchanged |
| Injected post-append failure | Error returned, no false success |
| `null`/array/scalar document | Corruption, not a zero-value record |
| Corrupt JSONL line | Classified failure, never an empty ledger |
| Rotation failure | Append fails; sequence does not reset |
| Lock held | `STORE_LOCKED`; no lock stealing |
| Symlinked run dir, record, or lock-as-file | Rejected, never followed |
| Leftover temp file | Ignored by readers, never parsed |
| Oversized record or line | Bound failure before writing |
| Close with in-flight work | Drain, then close; never a cut critical section |
| Close that cannot drain in time | `TIMEOUT`, new work already rejected, root retriable |
| Operation after close | `STORE_CLOSED`, never an unclassified filesystem error |
| Crash mid-append, torn final line | Reads and appends fail closed until `RepairLedger` drops only the torn tail |
| Interior corruption, even beside a torn tail | Repair fails classified and writes nothing |
| Crash leaving a lock directory behind | Reads stay inspectable; `AcquireLease` reclaims once the lease lapses |
| Zombie write after a generation moved on | `STALE_LEASE` on append, record write, transaction, repair, and release |
| Crafted record installing or renumbering a lease | `INVALID_LEASE` / `STALE_LEASE`; only `AcquireLease` changes generations |
| Two processes reclaiming one stale lock | Exactly one wins the rename-aside plus `Mkdir`; the loser gets `STORE_LOCKED` |

## Non-goals

No run manager, create/inspect orchestration, `Run.Close`, resource-ledger
lifecycle, CLI surface, Git execution, snapshot integration, or compatibility
verdicts. The lease operations here are store primitives; the manager that
drives a heartbeat loop and a resume flow is the next milestone's work.