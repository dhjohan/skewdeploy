# ADR 0005 — Durable resource ledger with verified removal

## Status

Accepted (M1).

## Context

ADR-9 requires that every created resource is recorded under a stable key
*before* creation and removed in dependency order *after verified removal*,
with `Run.Close(ctx, terminal)` as the single shutdown path owning lease
completion, heartbeat shutdown, reconciliation, and terminal persistence.

The contract layer already declared `domain.LedgerResource` (key, kind,
createdAt, removedAt, verifiedRemoved, closeError, dependsOn) with per-entry
validation, and `domain.LedgerSchemaVersion`, but nothing persisted a
resource: no run had ever recorded one, and the shutdown path had nothing to
close.

## Decision

**One bounded, atomically replaced whole-set document per run
(`resources.json`), fenced like every other write.**

- **Representation.** The set is written whole through the existing
  `writeFileAtomic` path rather than appended to. `LedgerResource` is updated
  *in place* when a resource is removed (`removedAt`, `verifiedRemoved`,
  `closeError` are fields of the entry), so an append-only file would force a
  merge on every read; and because the set is bounded, the whole-set document
  stays small and has none of the torn-tail class that made the events ledger
  need a repair path. The file wraps the entries with
  `schemaVersion: skewdeploy.ledger.v1`; an unknown version fails closed.
- **Recording before creating.** `AddResource` writes the entry and the
  `LEDGER_RESOURCE_ADDED` event in one fenced critical section. A crash
  between the ledger write and the resource creation leaves an entry with no
  resource behind it — a leak the shutdown path can see and close — rather
  than a resource with no entry, which leaks invisibly. An entry that arrives
  already marked removed is rejected: an entry exists to record a resource
  that does not exist yet, so a born-dead entry is a contradiction (the
  general per-entry validator accepts removed entries because the update path
  must write them).
- **Verified removal.** `RemoveResource` refuses to mark a removal without
  the caller's proof that the resource itself is gone (`verified=false` is
  `INVALID_RECORD`), and a verified removal records the time, the proof, and
  any `CloseError` on the entry. A shutdown records what it could not verify
  instead of dropping the resource. Marking a removal is **idempotent**: the
  durable entry already records it, so a retried close after a crash is a
  no-op with no duplicate event.
- **`CloseError` is untrusted runtime text.** The store bounds its message
  (`MaxEventDetailLen`) but never sanitizes it — the store has no redaction
  seam and `ReportError` carries no redaction flag — so the contract is
  caller-redacted, the same one `Manager.Finish`'s reason follows. Durable
  state is copied into reports and issues, so a caller that passes unredacted
  text is in breach of the redaction rule.
- **A resource write is not a rollback.** The set write and the event append
  are individual atomic writes inside one critical section; if the append
  fails, the entry stays durable with no audit line, exactly as `AcquireLease`
  accepts (the durable record is the source of truth, the events are its audit
  trail). A retry then fails as a duplicate key, which keeps the ledger
  non-duplicating under a crash-retry loop. This is pinned by
  `TestResourceSetWriteIsDurableWhenTheEventAppendFails`.
- **Fencing and terminal immutability.** Resource writes are fenced against
  the run's lease exactly like record and event writes, so a zombie holding an
  earlier generation gets `STALE_LEASE` and cannot change the set. A terminal
  run rejects resource writes with `TERMINAL_IMMUTABLE` *explicitly*: a
  terminal record releases its lease, which would otherwise leave the fence
  silent for the nil-on-nil case and let an unleased caller write into a
  finished run.
- **Unleased runs follow the store's uniform rule.** A run that was never
  leased admits a nil lease (identical to `WriteRecord`), rather than
  special-casing resource writes; the lifecycle manager only records
  resources for a running, owned run.
- **Bounds.** `domain.MaxResourcesPerRun` (64) bounds the set and
  `Options.MaxLedgerBytes` (1 MiB default) bounds the encoded document; both
  are `CAPTURE_LIMIT` and leave the previous set byte-identical.
- **Set-level validation.** A new pure `domain.ValidateLedgerResourceSet`
  enforces the count bound, key uniqueness, and dependency existence: a
  `DependsOn` entry naming a key the set does not contain is a state-machine
  defect, because ADR-9 creates the dependency before the dependent.
- **Reads.** Absence of `resources.json` is an empty set — recording zero
  resources is legitimate. A present-but-unusable file (empty, truncated,
  non-object, duplicate JSON key, wrong schema, trailing content, symlink) is
  `INVALID_RECORD` (or `PATH_ESCAPE` for the link): a damaged ledger can never
  read as "the run has no resources".
- **Event contents carry only validated fields.** Audit details name the key
  and kind (both charset-restricted); the untrusted `CloseError.Message` stays
  on the entry. That keeps the `Redacted: true` assertion on the event honest
  without `runstore` importing the redaction seam.

### Rejected alternatives

- **Append-only JSONL per resource.** Rejected: updates are intrinsic to the
  entry shape, so it needs merge-on-read and a torn-tail class; the events
  ledger only gets away with append-only because events are immutable.
- **Resources inside `run.json`.** Rejected: record and ledger would share a
  size bound and a write path, so one 65th resource would reject record
  updates too; the schema versions are versioned independently for this
  reason.
- **Store-level closure of dependents.** Rejected: the store records order
  and proof; dependency-ordered verified closing is the shutdown path's job
  (the follow-up that consumes this ledger).

## Consequences

- `RunTx` gains `ReadResources`/`WriteResources`, the locked halves, so the
  shutdown path can batch resource mutations inside one `Mutate` and own its
  own event ordering.
- The three canonical store tables (fencing, admission balance, classified
  and labelled errors) and the closed-store table are extended with the three
  new public methods; the arch guard keeps the rest of the boundary honest.
- Depends on ADR 0004 (atomic replacement, bounded reads, fencing) and ADR
  0003 (run schema, event ledger, `LedgerResource` contract).