# ADR 0015 — Close refuses to terminalize while resources are unverified

## Status

Accepted.

## Context

ADR 0006 established the resource-aware shutdown path: sweep the ledger in
reverse dependency order, record a failed verification on the entry, and only
then write the caller's terminal outcome. Its "Final transaction" section
treated cleanup failures as evidence that stays visible — the entry keeps its
`CloseError`, the `LEDGER_RESOURCE_CLOSE_FAILED` event is appended, and the
terminal record is written regardless.

That made a leak unrecoverable. Once `Close` writes the terminal record, every
later operation is fenced out: a second `Close` is `TERMINAL_IMMUTABLE`, and
`RecordResource` refuses a terminal run, so the entry stays in the ledger
marked unremoved with nobody left who can clean it up. A run whose daemon was
unreachable during cleanup therefore ended in a terminal `COMPLETED` record
next to a container or volume that still existed. The operator's only
remaining options were manual Docker work or accepting the leak.

## Decision

`Manager.Close` terminalizes only when every ledger resource is verified
removed. If any resource's verification failed, `Close` returns a classified
error and writes **no** terminal record:

- the run stays `RUNNING` and resumable, with its lease renewed across the
  sweep so a slow sweep cannot self-fence;
- the error names the unverified keys in a bounded, redacted detail
  (`close incomplete: N resource(s) could not be verified as removed: ...`),
  classified `COMMAND_FAILED` under `opRunClose`;
- the sweep's durable progress is kept exactly as before: verified removals
  stay removed, each failure stays on its entry with its `CloseError` and
  close-failed event.

Retrying `Close` skips the already-removed entries and re-attempts only the
unverified ones. Terminalization happens only once the whole set verifies.

The final fence is unchanged: it still validates each entry against its
preflight identity and the allowed close outcome, and still refuses to
finalize against a set the sweep cannot vouch for. This ADR adds one gate in
front of that fence — the "is the set clean?" question — and nothing else.

## Rejected alternatives

- **Terminalize and surface the failure in the report only.** This is ADR
  0006's behavior. Rejected: it produces an unrecoverable leak behind a
  success-shaped terminal record, which is precisely the failure mode the
  resource ledger exists to prevent.
- **A new error kind such as `CLOSE_INCOMPLETE`.** Rejected for now. The
  existing vocabulary already has a stable place for "a command failed," and
  the per-resource failures remain visible on the ledger entries with their
  own classified kinds. The aggregate is a summary, not a new contract
  surface; callers that need per-resource detail read the ledger.
- **`--allow-unverified` on `run close`.** Rejected: an opt-out flag trains
  operators to terminalize leaks. The safe default is to refuse, and the
  supported recovery (fix the underlying resource, retry) is always available.
- **Refuse the whole close up front when any resource is unverified.**
  Impossible to know before sweeping, and it would discard the verified
  removals a previous sweep made durable.

## Consequences

- `run close` now exits non-zero with the unverified keys on stderr and
  stdout empty when cleanup cannot be proven. The supported recovery is to
  fix the underlying resource (or the daemon) and re-run `run close`; the
  retry skips verified-removed entries and does not duplicate events.
- `Close` renews the run lease before each resource, so a sweep that
  outlives the lease TTL no longer aborts mid-way with `LEASE_EXPIRED`.
- Tests that pinned "close terminalizes with recorded failures" were rewritten
  to the refuse-then-resume contract, and a new test proves the full
  refuse-then-recover path end to end.
- ADR 0006's "Cleanup failures never overwrite the caller's outcome. They
  stay visible through unremoved entries" remains true about *visibility*, but
  is superseded about *terminalization*: a failed verification now prevents
  the terminal record entirely instead of coexisting with it.
- `Reconcile` is unchanged: it still writes terminal `ERROR` and never sweeps.
  A reconciled run therefore still cannot be cleaned by `Close`, because
  `Close` refuses terminal runs. That interaction is out of scope for this
  ADR and is tracked separately.
