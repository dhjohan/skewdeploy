# ADR 0008 — Crash reconciliation of a run

## Status

Accepted (M1). Completes the heartbeat half of ADR-9 that ADR 0007 left
open: ADR 0007 built the loop that keeps a live holder's lease fresh; this ADR
builds the operator path for when the holder is gone.

## Context

A run whose holder crashed is stuck: its lease lapses, no process renews it,
and the durable record says `RUNNING` forever. `Reclaim` exists for exactly
this, but reclaiming only takes ownership — something still has to record that
the run ended. Without a terminal record, `Inspect` keeps reporting a live run
that no process owns, and nothing distinguishes "crashed" from "running".

The domain layer already had everything this needs: `RunStatusError`,
`RunOutcomeError`, the `RUNNING -> ERROR` and `CANCELLING -> ERROR`
transitions, the `RUN_RECONCILED` event type, and `TerminalRecord.Reconciled`
("set only by crash reconciliation and never by a normal close"). The public
`RunReport` embeds `Terminal`, so the flag is already visible to any reader.
So this is a `Manager` decision, not a contract change.

## Decision

### API

`Manager.Reconcile(ctx, runID, reason) (domain.RunRecord, error)` writes the
terminal `ERROR` record for a run whose holder has crashed. It returns the
terminal record, like `Finish` and `Close`.

### The live-lease guard

Reconciliation refuses any run whose durable lease is still live:
`LEASE_NOT_OWNED`, "the run's lease is still live; its holder has not
crashed". This guard is at the manager, not the store, and that placement is
the point of this ADR.

The store's fence compares the **presented** lease to the **durable** one
(`fencedWriteGuard`): same holder, same generation, unexpired. A caller that
merely *read* the record holds a lease that passes that comparison, because
reading gives you the durable lease itself. The generation is the fencing
token; the holder string is not a claim of ownership. Two consequences:

- A renewal (`Heartbeat`, `Run`) presenting a read-off lease is harmless: a
  renewal is idempotent and the real holder is alive.
- A **terminal** write presenting a read-off lease is not harmless: it would
  terminalize a run whose holder is actively heartbeating.

`ReclaimLease` cannot close the hole for `Reconcile`, because for the same
holder on a live lease it is an idempotent no-op that hands the lease back.
So `validateReconcileRequest` checks liveness itself, and the same rule
covers a run another holder reclaimed after the crash: a live lease is live
whoever owns it.

The guard runs before anything is written, and the transition is revalidated
inside the final transaction, so a status change between the preflight and the
write cannot slip a reconcile into a terminal run.

Preflight refusals, in order: nil context (`INVALID_RECORD`), terminal run
(`TERMINAL_IMMUTABLE` — so a second reconcile is a no-op), illegal transition
(`INVALID_TRANSITION`, e.g. `CREATED` has no edge to `ERROR`), nil lease on a
live status (`INVALID_RECORD`), live lease (`LEASE_NOT_OWNED`).

### The write path

Reconciliation reclaims the lapsed lease first, through the existing
`ReclaimLease` — which installs a new generation **and repairs a torn ledger
tail in the same critical section**, and a crash may have torn the tail. Then
one fenced `Mutate` presents the reclaimed lease: re-read, revalidate the
transition, append `RUN_RECONCILED` and `RUN_STATUS_CHANGED`, then write the
terminal record via the shared `finishLocked`, now parameterized with
`reconciled: true`. Both existing callers of `finishLocked` (`Finish`,
`finalizeClose`) pass `false`, so a normal close never marks itself
reconciled.

The events come before the record because both append paths reject a
terminal run; appending after the terminal write would be fenced as stale.
This is the same ordering `finalizeClose` already uses.

### Reconciliation never sweeps resources

`Reconcile` writes a terminal outcome, not a cleanup. `Close` remains the only
operation that verifies and removes ledger resources. A crashed run's leftover
resources stay visible as unremoved entries and in the report — the honest
picture of a crash. The operator runs `Close` afterwards if cleanup is wanted.

### Accepted limitation

A live-but-slow holder that overruns its TTL is treated as crashed, and its
late heartbeat is fenced out by the new generation. That is the price of a
lease fence and is identical to how `Reclaim` already treats a lapsed holder.

## Rejected alternatives

- **A store-level terminal write under an expired lease.** It would need a
  deliberate exception in `fencedWriteGuard`, which refuses expired leases
  outright, plus a new public store method (which drags in the canonical
  `runstore` tables the arch guards enforce) and its own ADR. The reclaim +
  fenced `Mutate` path already exists, every step is fenced, and
  reconciliation *is* recovery — reusing `ReclaimLease` is the documented
  path, not a shortcut.
- **Auto-reconciliation when the loop loses its lease.** Reconciliation is a
  policy decision about a crashed holder. The loop reports `STALE_LEASE` and
  stops; an explicit `Reconcile` decides, keeping the one-coordinator fencing
  model of ADR 0004 intact.
- **A separate `reconcileLocked` writer.** A near-duplicate of the one helper
  that owns the terminal record. Parameterizing `finishLocked` keeps a single
  terminal writer and makes the flag unenforceable to skip in one path.
- **Sweeping resources during reconciliation.** It would hide the crash's
  real cost and duplicate `Close`'s job; the audit trail should show what was
  left behind.

## Consequences

- `Reconciled: true` in a terminal record now means exactly "a lapsed holder
  was reconciled", and `false` means a normal close — the report distinguishes
  them without a new field.
- M1's crash-reconcile gate now has a subject: the falsification suite in
  `internal/run/reconcile_test.go` covers the live-lease refusal (including
  the holder's own manager, which `ReclaimLease`'s no-op path would otherwise
  let through), idempotency, both legal transitions into `ERROR`, no-sweep,
  redaction, store-closed, and concurrent callers.
- Known store property surfaced by the concurrent test: two `Store`
  instances racing `ReclaimLease` can both append `LEASE_RECLAIMED`, because
  `withLockForAcquire` reclaims the lock directory whenever the durable lease
  is expired. The terminal `Mutate` is still fenced, so exactly one
  reconciliation commits. Pre-existing, one-coordinator model; not changed
  here.
- `Reconcile` is what the `skewdeploy run reconcile` command will wrap in
  Phase 4.
