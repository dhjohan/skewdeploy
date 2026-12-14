# ADR 0009 — The `run` command surface

## Status

Accepted (M1, Phase 4). Closes the CLI half of M1's durable-run-state
milestone: `skewdeploy run create|inspect|close|reconcile|list`.

## Context

The manager API (`internal/run`) was complete through ADR 0008 — create,
start, heartbeat loop, resource-aware close, reconcile, inspect, list — but
only `create` and `inspect` were reachable from the CLI. The remaining
lifecycle operations had no command surface, and M1's gate requires the
path-escape behaviour to be exercised at the command boundary, not only
inside the store.

## Decision

### Commands

```text
skewdeploy run create    [--state-root DIR] RUN_ID
skewdeploy run inspect   [--state-root DIR] RUN_ID
skewdeploy run close     [--state-root DIR] --outcome OUTCOME [--reason TEXT] RUN_ID
skewdeploy run reconcile [--state-root DIR] [--reason TEXT] RUN_ID
skewdeploy run list      [--state-root DIR]
```

Flags precede the run id (the Go flag convention); `list` takes no
positional argument. The state root defaults to the OS user cache directory
and, via `DefaultRunDeps`, the process working directory is the containment
root: a state root inside the target repository is rejected with
`PATH_ESCAPE` before any durable state is opened.

### Output contract

All output is one JSON document on stdout, HTML-escaped
(`SetEscapeHTML(true)`), path-free (the reports are `domain.RunReport` /
`domain.RunListReport` / `run.Inspection`, which never carry a host path,
credential, or verdict). **Success means the durable transition committed:**
the JSON is written only after the manager returned the terminal record (or
the listing) without error. On any failure stdout stays empty, the
classified error goes to stderr, and the exit code is 2 (130 for a caller
cancellation). A caller that ignores the exit code still cannot mistake a
failed operation for a committed one, because nothing was printed.

Exit codes: 0 success, 2 usage error or classified failure, 130 when the
caller's context was cancelled.

### `close` vs `reconcile`

`run close --outcome` accepts `COMPLETED`, `FAILED`, or `CANCELLED`.
`ERROR` is rejected at the CLI with a usage error: the transition table
would legally allow `RUNNING -> ERROR` through `Close`, but the
`Reconciled: true` ERROR write belongs exclusively to `run reconcile`
(ADR 0008), and a close writing `ERROR` with `Reconciled: false` would blur
exactly the distinction the terminal record was designed to make. `--reason`
is optional on both and is redacted and bounded by the manager before
persistence; it is never echoed into audit event details.

### `list`

`run list` emits `domain.RunListReport` (`skewdeploy.run-list.v1`): the
sorted run ids from `Store.ListRuns`, each projected through
`NewRunReport`. The listing fails closed — one corrupt record fails the
whole command — rather than silently dropping a run. An empty store is an
empty list, exit 0.

### What is deliberately not wrapped yet

`Manager.Run` (the heartbeat loop, ADR 0007) has no command: there is no
work in M1 for a command to hold a lease while doing, so a blocking
`run` subcommand would only be a lease-holder with nothing to do. M4
(controlled execution) owns that surface. `Manager.Heartbeat`, `Start`,
and `Reclaim` likewise stay manager-only until a command needs them.

## Rejected alternatives

- **Printing a partial report on failure.** Any stdout output on a failed
  operation lets a pipe consumer treat it as success. Empty stdout on
  failure is the contract; stderr carries the error.
- **Letting `close` take `ERROR`.** See above: it would create
  `Reconciled: false` ERROR records and weaken ADR 0008's distinction.
- **A `--format text` mode.** One JSON shape keeps the output contract
  testable and path-free; humans can read the JSON.
- **Listing from the CLI by reading the state root directly.** Only
  `internal/runstore` touches durable files; the CLI goes through
  `Manager.List` like every other operation.

## Consequences

- The CLI is a thin surface: parsing, exit codes, and rendering only — all
  lifecycle rules stay in `internal/run` and below.
- M1's path-escape gate is exercised at the command boundary
  (`../escape` run ids on every subcommand, state-root containment through
  `DefaultRunDeps`) in `internal/cli` tests.
- `writeRunUsage` and the top-level usage text list all five subcommands.
