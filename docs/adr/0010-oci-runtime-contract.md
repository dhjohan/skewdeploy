# ADR 0010 — The OCI runtime contract

## Status

Accepted (M2). Defines the container-runtime boundary every later
execution milestone builds on: the `Runtime` interface, the frozen
failure-kind taxonomy (ADR-7), image resolution, and readiness.

## Context

M1 left a deliberate seam: `run.Options.CloseVerifier` is nil ("every
resource verified") until real resources exist. M2 must create, start,
inspect, and remove real containers and prove their removal — through one
boundary, so M3+ (sandbox spec, controlled execution, the Postgres
service) never speaks to a daemon directly.

Three constraints shape this ADR, all inherited scars:

- **Frozen kinds.** `oci.FailureKind` is a compatibility surface (ADR-7):
  every other package owns its vocabulary and carries the OCI kind as an
  attribute where one exists. The set is closed; adding a kind is an ADR.
- **Stale image pin.** A cached registry read can match neither index nor
  child manifest hours later. The digest procedure is double resolution:
  resolve the reference to a manifest digest, then resolve again and
  compare — a changed digest is `DIGEST_MISMATCH`, a missing platform is
  `PLATFORM_MISMATCH`. Containers are always created from the pinned
  `repo@sha256:<digest>` reference, never a mutable tag.
- **Socket isolation.** Only the trusted orchestrator talks to the daemon;
  the socket is never mounted into execution containers (PLAN §6.1).

## Decision

### Package and layering

`internal/oci` is a leaf boundary package: it imports only `internal/redact`
(registered in the arch layering allowlist with that justification) — not
`domain`, not the store. It never executes processes; the daemon API is the
only transport. `internal/run` will import it when the close verifiers land
(M2 PR C), extending the allowlist then.

### The interface

`Runtime` (resolved against a `Platform`):

- `ResolveImage(ctx, ref, platform)` — index → child manifest → digest,
  no pull.
- `Pull(ctx, ref, platform)` — fetch and return the verified resolution.
- `Create(ctx, ContainerSpec)` — spec carries a digest-pinned image and
  explicit resource bounds (zero = daemon default); validated before any
  daemon contact (`INVALID_SPEC`).
- `Start`, `Inspect`, `Stop` (grace period), `Remove`.

`State` is daemon-neutral (`Running`/`Paused`/`Exited`/`OOMKilled`/
`ExitCode`); **readiness in M2 means container-running** (`State.Ready()`).
An in-container probe seam may refine that later without changing `State`.

### Failure taxonomy

Fourteen frozen kinds: `DAEMON_UNAVAILABLE`, `IMAGE_NOT_FOUND`,
`PULL_FAILED`, `DIGEST_MISMATCH`, `PLATFORM_MISMATCH`, `INVALID_SPEC`,
`CREATE_FAILED`, `START_FAILED`, `INSPECT_FAILED`, `STOP_FAILED`,
`REMOVE_FAILED`, `OOM_KILLED`, `TIMEOUT`, `CANCELLED`. `oci.Error` mirrors
the repo's other boundary errors (kind + op + redacted bounded detail +
one wrapped cause, never-empty rendering). `KindOf` extracts the kind from
a wrapped failure and returns the empty kind for unclassified errors —
failures are still failures, but nothing pretends a kind exists where
none does.

### The fake

`oci.FakeRuntime` ships in the package: it records calls in order, returns
scripted errors verbatim, validates specs, and behaves like a tiny
faithful runtime. Every consumer boundary gets a deterministic fake — M3+
tests script daemon behaviour through it, and the adapter's own tests
script the client beneath it.

## Rejected alternatives

- **Reusing `domain.ErrorKind`.** ADR-7 froze the OCI vocabulary in the
  `oci` package; folding it into the shared domain enum would make every
  runtime-kind addition a domain change and blur the per-package
  taxonomies.
- **Shelling out to a `docker` CLI.** Process execution stays confined to
  `internal/source` (Git only, fixed argv) by repo rule; a CLI subprocess
  would also forfeit structured errors and bounded output. The adapter
  speaks the daemon API (modular Moby client per ADR-1; raw HTTP over the
  socket if the SDK pin does not hold).
- **A catch-all `INTERNAL` failure kind.** It invites lazy mapping in the
  adapter. Unmapped daemon failures classify into the operation's own
  `*_FAILED` kind with a redacted detail; the taxonomy stays meaningful.
- **Readiness as a daemon health probe.** Container-state readiness is
  the M2 contract; deeper probes belong with the services that need them
  (M5) behind the same `State`.

## Consequences

- M3's sandbox spec compiles to `ContainerSpec`; M4's supervised execution
  and M5's Postgres service consume `Runtime` without new daemon code.
- The close verifier (M2 PR C) maps `oci.FailureKind` into the ledger's
  recorded close error — the frozen kind travels as the attribute ADR-7
  prescribes.
- Changing the kind set now costs an ADR, by design: CI's frozen-set test
  (`TestFailureKindSetIsFrozen`) fails until it is updated deliberately.
