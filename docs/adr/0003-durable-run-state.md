# ADR 0003 — Durable run state, lease, ledger, and one shutdown path

- Status: accepted for the M1 contract layer
- Date: 2026-12-10

## Context

Later tiers will own real resources: source snapshots, processes, containers,
and database services. Those resources must survive a crashed CLI process, a
lost lease, and a concurrent second process without leaking state or without
claiming a success that never happened.

M1 adds the durable foundation only. A run is not an execution workload: no
migration runs, no compatibility verdict is emitted, and `PASS` appears
nowhere.

## Decision

### Contracts

`internal/domain/run.go` owns the pure contract:

- Schema versions `skewdeploy.run.v1`, `skewdeploy.run-events.v1`,
  `skewdeploy.ledger.v1`, and `skewdeploy.run-report.v1`, versioned
  independently so one surface can migrate without freezing the others.
- Lifecycle statuses `CREATED`, `RUNNING`, `CANCELLING`, and terminal
  `COMPLETED`, `FAILED`, `CANCELLED`, `ERROR`.
- A closed transition table. `CREATED -> RUNNING`; `RUNNING` may enter
  `CANCELLING` or terminate as `COMPLETED`, `FAILED`, or `ERROR`;
  `CANCELLING` may terminate as `CANCELLED` or `ERROR`. Any other pair, and
  any pair out of a terminal status, fails closed.
- Terminal outcomes are distinct from run statuses so infrastructure failure,
  cancellation, and a normal finish stay distinguishable.
- Classified error kinds: `INVALID_RUN_ID`, `INVALID_TRANSITION`,
  `TERMINAL_IMMUTABLE`, `LEASE_NOT_OWNED`, `LEASE_EXPIRED`, `RECORD_NOT_FOUND`,
  `STORE_LOCKED`, `STALE_LEASE`, plus `INVALID_LEASE`, `INVALID_RECORD`, and
  `RUN_EXISTS`.

`internal/redact` owns fail-closed sanitization of untrusted text before it
is persisted into events, ledger entries, reports, or logs.

### Reports

`RunReport` is versioned, path-free, and contains no host path, credential, or
compatibility verdict. A structural test asserts no durable contract field
names a verdict concept.

## Ledger

- A ledger entry exists before the resource is created and is marked removed
  only after verified cleanup.
- `verifiedRemoved` requires `removedAt`; a removal that cannot be verified
  keeps the entry unresolved.
- Dependencies are bounded, and an entry cannot depend on itself.

## Lease

- The lease is produced by atomic directory creation, never by trusting a
  process id.
- Required fields: holder, acquired time, last heartbeat, expiry, generation.
- Expiry is evaluated against an injected clock, so tests never sleep.
- A holder beyond the lease TTL is stale and may be reclaimed only after the
  expiry window, recorded as `LEASE_RECLAIMED`.

## Redaction policy

Before persistence, every caller-supplied string is control-stripped, bounded
to 512 runes, and scanned for credential shapes:

- Private key blocks.
- URIs carrying userinfo, including passwords containing spaces.
- `key = value` and `key: value` assignments for credential-like key names.
- Known token prefixes: `AKIA`, `gh[pousr]_`, `xox[baprs]-`, `sk-`, `AIza`,
  `glpat-`, `npm_`, and JWTs.

Credential-like mapping keys and struct field names are replaced outright at
any nesting depth. Anything that cannot be sanitized safely becomes a fixed
placeholder, so a redaction miss fails closed instead of passing through.

## Failure modes that must fail closed

| Failure | Required behavior |
|---|---|
| Terminal transition attempted | `TERMINAL_IMMUTABLE` |
| Disallowed transition | `INVALID_TRANSITION` |
| Malformed lease or record | `INVALID_LEASE` or `INVALID_RECORD` |
| Duplicate run identifier | `RUN_EXISTS` |
| Corrupt durable read | Classified failure, never zero-value data |
| Redaction miss | Fails the redaction test; value never persists |

## Non-goals

No durable filesystem store, run manager, lease reaper, `Run.Close`, CLI
surface, snapshot integration, Docker, PostgreSQL, migrations, lock probes,
MCP, or compatibility verdicts. Those arrive in the follow-on M1 PRs.