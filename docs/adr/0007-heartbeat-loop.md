# ADR 0007 — Heartbeat loop for a held run

## Status

Accepted (M1). Partial ADR-9 delivery: ADR-9 left heartbeat shutdown and
automatic reconciliation as later phases. This ADR lands the heartbeat loop;
reconciliation stays open.

## Context

`internal/runstore` always had the lease primitives — `AcquireLease`,
`Heartbeat`, and generation-fenced writes — and `Manager.Heartbeat` renews a
lease on demand. That is enough for a command that starts a run, does one
bounded thing, and finishes it. It is not enough for work that holds a run for
a while: the caller has to remember to renew, count the interval itself, and
decide what to do when a renewal is fenced.

ADR-9 leaves two follow-ups open: a heartbeat loop, and automatic
reconciliation of a crashed holder. They are separable, and only the loop is
needed to hold a run. The store's fencing already answers the hard question —
a process whose lease was reclaimed learns it on its next renewal as
`STALE_LEASE` — so the loop is a scheduling and exit-classification problem,
not a new durability mechanism.

## Decision

### API

`Manager.Run(ctx, runID) (RunSummary, error)` is the loop. `RunSummary` carries
the run id, the count of renewals the loop committed, and the span between the
first renewal and the exit, both stamped with the manager's injected clock. It
carries no durable state of its own: the store remains the authority for the
lease, and the summary only reports what the loop did.

`Manager.Heartbeat(ctx, runID) error` stays the single on-demand renewal with
its existing contract. `Run` is built on it.

### Preflight

`Run` validates before it renews anything, mirroring `Close` and `Finish`:

- a nil context is `INVALID_RECORD`, because the context is what bounds the
  loop — the same contract `Close` already enforces;
- a terminal run is `TERMINAL_IMMUTABLE`: it released its lease on its terminal
  write, so there is nothing left to renew;
- an unleased run is `LEASE_NOT_OWNED`: it never held a lease;
- a `HeartbeatInterval` at or beyond `LeaseTTL` is `INVALID_LEASE`, and a TTL
  too short to be divided into thirds is `INVALID_LEASE` too, rather than
  silently becoming a zero interval.

A refused request writes nothing and starts no timer.

### Loop mechanics

The loop renews once immediately — a run being held should not wait one
interval for its first renewal — then once per interval. Every renewal goes
through the existing fenced `Heartbeat` store path, and the loop presents the
lease its preflight read: identity and generation are what the fence compares,
and neither changes while the holder owns the run. `Run` adds no store
operation, no durable state beyond the `LEASE_HEARTBEAT` events the store
already appends, and no lock of its own.

The interval defaults to a third of the lease TTL. A third is not magic; it is
the smallest obviously-safe fraction — one renewal attempt inside the slot, so
a slow attempt and a retry both fit before the lease lapses.

### Exit classification

`Run` never returns nil on a lost lease. Every exit is a classified error, and
a caller that discarded the result must not be able to believe its run is still
owned:

| Exit | Kind | From |
|---|---|---|
| caller cancels | `CANCELLED` | the loop |
| caller's deadline passes | `TIMEOUT` | the store's context classification |
| lease lapsed | `LEASE_EXPIRED` | the store fence |
| run reclaimed by another holder | `STALE_LEASE` | the store fence |
| another path terminalized the run | `TERMINAL_IMMUTABLE` | the store |
| store closed underneath the loop | `STORE_CLOSED` | the store |

The preflight refusals above come from the manager and are `*domain.RunError`;
everything the store reports is the store's own `*runstore.Error`, unchanged by
the loop. Manager returns both, as `Heartbeat`, `Reclaim`, and the store-facing
path of `Close` already do.

An interrupted loop leaves the durable lease exactly as it was, so recovery is
`Reclaim` followed by `Run` with no repair step.

### Timing seam

`Options.HeartbeatGate` is the loop's wait between renewals: a function that
blocks until the next renewal is due and returns the context's error when the
caller ends the wait. Nil means the real clock, which waits one
`HeartbeatInterval` on a single ticker created for the loop's whole life.

The seam exists because a loop whose timing is `time.Sleep` or an unbounded
`time.Ticker` cannot be tested: `AGENTS.md` forbids sleep-based tests outright,
and a test that races a renewal while the harness changes durable state is
exactly the flake class the rule guards against. A test-supervised gate reports
"the loop is parked, nothing in flight" and then lets one renewal through, so
the state a test sets is the state the released renewal observes. The pivot is
a channel handshake, so the tests are deterministic without any sleeping.

## Rejected alternatives

- **Returning nil on caller cancellation.** Tempting, because it reads as a
  clean stop — but it puts a healthy-looking exit in the same channel as a
  fenced one, and a caller checking only `err != nil` would treat a lost lease
  as a normal shutdown. Cancelling is `CANCELLED`, like every other exit.
- **Reconciling automatically when the loop loses its lease.** Reconciliation
  is a policy decision about a crashed holder, not something a renewal loop
  should do on the way out. The loop reports `STALE_LEASE` and lets an
  explicit `Reclaim` recover, which keeps the one-coordinator fencing model of
  ADR 0004 intact and reconciliation reviewable.
- **Re-reading the record between renewals.** The store already fails closed:
  a terminal run or a reclaimed generation is refused on the next renewal, so
  an extra read per interval buys nothing and makes the loop a second writer.
- **A fresh ticker per interval.** An interval is a period; rebuilding the
  timer per iteration accumulates drift and opens a window where the lease
  lapses between the stop of one ticker and the start of the next.
- **Carrying the renewal clock in the Manager.** The lease's slot is decided by
  the store's injected clock and the TTL the caller configured, and the lease
  it renews is the durable one. A second clock is a second truth.

## Consequences

- M1's gate names `-race` heartbeat tests; the loop is now the subject those
  run against, and it owns no lock that a test has to share, so the race
  surface is the renewal's own critical section.
- `Run` is the surface the `skewdeploy run` command will wrap; it deliberately
  blocks, so the CLI call owns the context that bounds it.
- Reconciliation still writes terminal `ERROR` with `Reconciled: true` and
  `RUN_RECONCILED`, and remains the next step: `finishLocked` still hardcodes
  `Reconciled: false` and will need a flag or a sibling when it lands.
- No new public store method, so the canonical runstore tables in
  `internal/runstore` keep their existing rows.