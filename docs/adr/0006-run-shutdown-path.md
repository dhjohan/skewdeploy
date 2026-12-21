# ADR 0006 — Resource-aware run shutdown path

## Status

Accepted (M1).

## Context

ADR 0005 landed the durable resource ledger with verified removal, but the
shutdown path that consumes it did not exist. `internal/run.Manager` had a
single `Close(ctx)` that only drained and closed the underlying store, while
the lifecycle manager exposed `Finish` as its terminal write. ADR-9 requires
one shutdown path that closes recorded resources in dependency order after
verified removal, keeps partial progress recoverable, and only then persists
the terminal outcome.

Three operations with different scopes now share the word “close”, so the
names must say which is which:

- **run shutdown** closes a run's resources and records its terminal outcome;
- **store shutdown** rejects new operations, drains in-flight work, and
  releases the state root;
- **finish** is the terminal-only lifecycle write with no resource sweep.

## Decision

### API split

`Manager.CloseStore(ctx)` is the store shutdown (formerly `Manager.Close`).
`Manager.Close(ctx, runID, outcome, reason)` is the run shutdown.
`Manager.Finish(ctx, runID, outcome, reason)` remains the terminal-only
operation. `runstore.Store.Close(ctx)` is unchanged. `Close` requires a
non-nil context: the caller owns any deadline for external verifiers, so a nil
context is a classified caller error before any write or verifier is selected.

### Shared terminal write

`finishLocked(tx, current, outcome, reason)` owns only the terminal record
mutation and `tx.WriteRecord`: it sets status and terminal outcome, stamps
`FinishedAt`/`UpdatedAt` from the injected clock, clears the lease, preserves
`Reconciled == false`, and writes. Callers own reading, validating, ledger
state, and event ordering. `Finish` keeps its exact audit sequence
(`RUN_STATUS_CHANGED` → terminal write → lease released); `Close` inserts its
lifecycle events around the same helper. `Finish` never delegates to `Close`.

### Close as preflight, sweep, and final transaction

**Preflight (read-only).** `Close` rejects an unknown outcome (so it cannot
fall through `RunOutcome.Status` as `ERROR`), an illegal transition, an
expired durable lease (`LEASE_EXPIRED`; recovery is `Reclaim` then `Close`),
and a malformed or cyclic resource set. A rejected request writes nothing and
invokes no verifier.

**Close started.** One fenced `Mutate` re-reads the record, revalidates the
transition, reads ledger state, and appends `RUN_CLOSE_STARTED`.

**Sweep (outside store locks).** The deterministic order comes from pure
`domain.LedgerCloseOrder`, which validates the set first, closes dependents
before dependencies, and selects ready keys lexicographically so map iteration
never changes the audit order. Already-removed entries stay in the graph for
cycle detection; the manager, not the ordering function, skips their cleanup.

Each resource is verified by `Options.CloseVerifier` (nil means verified for
the M1 seam) and, on success, removed through the existing public
`RemoveResource` with `verified=true` — one fenced critical section per
resource. A verification failure is recorded in its own transaction:
re-read the set, keep `RemovedAt` nil and `VerifiedRemoved` false, store a
bounded redacted `CloseError`, write, and append
`LEDGER_RESOURCE_CLOSE_FAILED` with only the key and classified error kind.
The sweep continues with independent siblings. Cancellation stops it, and
completed removals stay durable, so a later close resumes without duplicate
events.

**Final transaction.** One fenced `Mutate` re-reads the record, revalidates
the transition, validates the durable resource set as a whole, and only then
appends `RUN_CLOSE_FINISHED`, `RUN_STATUS_CHANGED`, and calls `finishLocked`.
`RUN_CLOSE_FINISHED` means the sweep and its evidence finished; it does not
assert that every resource was removed. Cleanup failures never overwrite the
caller's outcome. They stay visible through unremoved entries, `CloseError`,
and close-failed events.

> **Amended by [ADR 0015](./0015-close-refuses-unverified-resources.md).**
> Cleanup failures no longer coexist with a terminal record: `Close` now
> refuses to write one while any resource is unverified, returning a
> classified error naming the unverified keys and leaving the run `RUNNING`
> and resumable. The final-transaction postconditions described below are
> unchanged; only the precondition on terminalizing is added.

**Final resource-set postconditions.** `validateCloseSetFinal` decides whether
the set the close is about to terminalize is still the set it swept. It is a
postcondition per entry, not a membership test, because "this sweep touched
this key" says nothing about the state the sweep left it in:

- an entry the sweep removed must be `RemovedAt != nil`, `VerifiedRemoved`,
  and `CloseError == nil`;
- an entry whose verification failed must be unremoved, unverified, and carry
  exactly the bounded close error the sweep recorded for it;
- an entry no sweep action applied to must equal its preflight entry field for
  field;
- `Key`, `Kind`, `CreatedAt`, and `DependsOn` must be unchanged for every
  entry, because they are the resource's identity rather than its close state;
- no key may be added or missing.

Anything else is `INVALID_RECORD` and the terminal write is skipped, so the run
stays resumable rather than terminalized against a set the sweep cannot vouch
for. A concurrent removal the failure recorder observes is reported as a
removal, so a resource that is genuinely gone is not stranded by its own
cleanup race; an entry that was removed with an error still attached, or
otherwise edited under the same lease, is not silently accepted.

### Terminal event immutability

Both append paths, the public `AppendEvent`/`appendLocked` and
`RunTx.AppendEvent`, go through `assertEventAppendable`: a terminal record is
`TERMINAL_IMMUTABLE` even when both leases are nil, and only a live run
continues to the lease fence. The terminal check precedes fencing because a
terminal record has no lease, so nil-on-nil fencing alone would admit an
unleased writer.

### Rejected alternatives

- **`Finish` delegating to `Close`.** Rejected: `Finish` would synthesize
  close events it never performed and change every existing run's audit trail.
- **One sweep-wide `Mutate`.** Rejected: verification is external work and
  must not run under the store lock; one section per resource also keeps
  partial progress durable.
- **Verification under the lock.** Rejected: an external verifier inside the
  critical section blocks the whole state machine on cleanup.
- **Ordering inside `runstore`.** Rejected: it is a pure domain graph rule
  over the ledger contract, not a store concern.
- **Pruning removed entries before cycle validation.** Rejected: a consistent
  set could then look like a dangling dependency, and a live cycle could hide.
- **Dropping failed resources.** Rejected: a failure would disappear from
  durable state instead of remaining auditable.
- **Auto-reclaim during close.** Rejected: an expired lease must surface as
  `LEASE_EXPIRED` so recovery stays an explicit `Reclaim`.
- **Multi-coordinator mutual exclusion in M1.** Rejected: the documented
  one-coordinator fencing threat model is unchanged; the final revalidation
  makes concurrent closes have one terminal winner without redesigning it.

## Consequences

- Normal close leaves `Reconciled == false`; only crash reconciliation sets it
  (Phase 3).
- Both append paths reject terminal runs, which removes the former nil-on-nil
  lease hole and changes the terminal-append expectation from `STALE_LEASE` to
  `TERMINAL_IMMUTABLE`.
- `internal/domain` gains `LedgerCloseOrder` and the
  `LEDGER_RESOURCE_CLOSE_FAILED` event; no new public store method is added, so
  the canonical store tables keep their existing rows.
- Depends on ADR 0004 (durability and fencing) and ADR 0005 (resource ledger).
- The final fence is a whole-set postcondition, so a close that fails it leaves
  the run resumable with `RUN_CLOSE_STARTED` already recorded: that event means
  "a close was attempted", not "the close completed". A retried close appends
  its own `RUN_CLOSE_STARTED` and, on success, one `RUN_CLOSE_FINISHED`.
- Concurrency stays inside the documented one-coordinator fencing model: the
  final fence narrows the accepted post-close states instead of adding mutual
  exclusion, so concurrent closes still have exactly one terminal winner.
