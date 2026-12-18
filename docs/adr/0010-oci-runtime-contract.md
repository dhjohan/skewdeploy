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

## As-built: the Docker adapter (M2 Step 2)

The adapter landed in `internal/oci/docker.go` against the modular Moby
client, pinned exactly: `github.com/moby/moby/client v0.6.4` and
`github.com/moby/moby/api v1.57.1` (Apache-2.0; subdir modules of
`moby/moby`, never the `+incompatible` monorepo, per ADR-1). The adapter
talks to a narrow `dockerAPI` seam (ping, distribution inspect, pull,
image inspect, container create/start/inspect/stop/remove) that
`*client.Client` satisfies directly; tests script the seam, so no daemon
is needed for the unit suite.

Two as-built details the contract did not pin down:

- **Index resolution.** `DistributionInspect` cannot select a child
  manifest of a multi-arch index, so when the descriptor is an index the
  adapter pulls the requested platform and reads the child digest back
  from image inspect (`RepoDigests`). The double-resolution compare runs
  on the descriptor digest in both paths; requesting a platform the index
  does not list fails `PLATFORM_MISMATCH` before any pull. Pinned
  references are always the pure `name@digest` form (tag stripped).
- **Error mapping.** One funnel (`mapDaemonError`): context failures keep
  `TIMEOUT`/`CANCELLED`; `errdefs.IsUnavailable` → `DAEMON_UNAVAILABLE`;
  `errdefs.IsNotFound` → the caller's not-found kind (`IMAGE_NOT_FOUND`
  for resolution/pull, the op's `*_FAILED` for container lifecycle);
  everything else → the op's `*_FAILED` kind (for resolve, the fetch
  failure is `PULL_FAILED`). Details are static strings; the daemon cause
  is wrapped, never rendered — a test pins that socket paths and
  credential-shaped text cannot reach the message.

`NewDockerRuntimeFromEnv` builds the client from the environment and
pings once, so an unreachable daemon fails construction as
`DAEMON_UNAVAILABLE`. `Remove` is forced deletion; callers that want
grace stop first. `./internal/oci` joined CI's repeated-core `-count=5`
list in the same PR.

## As-built: close verifiers (M2 Step 3)

`run.CloseVerifierForRuntime(rt)` fills the M1 seam. For each ledger
entry (`<kind>:<id>` keys; prefix must equal `Kind`) it proves absence:
inspect → absent is verified; present is removed and re-inspected;
still-present is a failure. Absence is decided by `oci.IsNotFound`
(`errdefs.IsNotFound` through the wrapped cause), never by kind alone —
an `INSPECT_FAILED` from a down daemon must not read as "gone". Kinds the
runtime does not own (`container`, `volume`) and malformed keys are
refused `INVALID_RECORD`; the entry stays unremoved with the failure
recorded, per the M1 close contract.

`Runtime` grew `InspectVolume`/`RemoveVolume` for this (volumes are
created by their owners — M5 — never by the runtime contract).
`oci.IsNotFound` is the exported absence check; the fake wraps
`errdefs.ErrNotFound` on absent containers/volumes so fake and adapter
agree.

Ledger recording maps frozen kinds onto the domain vocabulary
(`failureKindToDomain`): `TIMEOUT`→`TIMEOUT`, `CANCELLED`→`CANCELLED`,
`DAEMON_UNAVAILABLE`→new `domain.ErrorKindDaemonUnavailable`, everything
else → `COMMAND_FAILED` with the OCI text preserved in the message.

CLI wiring: `RunDeps.NewManager` now takes the verifier;
`NewCloseVerifier` builds it (production: `NewDockerRuntimeFromEnv` →
`run.CloseVerifierForRuntime`) for `run close` only, before the manager
opens. A construction failure (daemon down) refuses the command with
nothing written — cleanup is never claimed without proof capability,
and no other subcommand pays a daemon ping. Layering gained two edges
with written justification: `run → oci`, `cli → oci`.

## As-built: real-Docker integration tests (M2 Step 4)

`internal/oci/docker_integration_test.go` exercises the adapter against
a real daemon: lifecycle (resolve pinned digest → create → start →
running → stop → exited → remove → absent), OOM classification (a
container allocating past its memory limit reports `OOMKilled` with
exit 137), image-not-found, and double-resolution stability against a
live registry. Two design points:

- **Gate.** `requireDockerRuntime` pings once via
  `NewDockerRuntimeFromEnv` and `t.Skip`s with a written reason when no
  daemon answers — the same environment-prerequisite pattern as the git
  integration fixtures. On this Windows workstation (no daemon) the
  suite skips; on `ubuntu-latest` CI it runs for real, in the dedicated
  `OCI integration tests (real Docker)` step of the `verify` job. The
  general unit-test step passes `-skip Integration`, and so does the
  Race-tests step: re-running the real-Docker suite under the race
  detector was observed borderline-unstable on `main` (two same-shape
  `ResolveImage` daemon failures — run 49482788305 and its rerun — on a
  tree whose pull-request run was fully green), while the dedicated and
  repeated-core steps passed on the same runners; the race detector's
  job is data-race detection, not daemon gating. The repeated-core list
  additionally exercises the suite at `-count=5`.
- **OOM observability.** The kernel kills an over-limit container with
  SIGKILL (exit 137), but the daemon's `OOMKilled` flag is not reliably
  propagated (observed false on ubuntu-latest's daemon), so the
  integration test asserts exit 137 and logs the flag rather than
  asserting it. The adapter faithfully maps whatever the daemon reports.
- **Registry not-found quirk (found by the suite's first CI runs).** The
  daemon's distribution endpoint does not surface a missing image as an
  errdefs not-found. Observed against a real daemon (error chain from
  CI): Docker Hub's auth service refuses a token scope for a nonexistent
  repository, and the daemon propagates it as a **500** carrying
  `unauthorized: authentication required` — neither `ErrNotFound` nor a
  clean 401 the client could classify. `distribution()` therefore
  treats three further absence signals as `IMAGE_NOT_FOUND`, scoped to
  distribution reads only: `errdefs.ErrUnauthenticated` (daemons that do
  return a clean 401), the stable OCI distribution codes
  (`MANIFEST_UNKNOWN`/`NAME_UNKNOWN`), and the registry's
  `unauthorized: authentication required` message. For anonymous public
  resolution a private image without credentials reads the same way —
  "not resolvable" is the actionable classification. Container and
  volume absence still goes through `errdefs.IsNotFound` on the cause.
  Unit-tested all ways (registry-code, clean-401, and daemon-500
  unauthorized errors → `IMAGE_NOT_FOUND`; generic registry failure →
  `PULL_FAILED`).
- **Spec growth.** The OOM test needed a command, so `ContainerSpec`
  gained `Command []string` (nil = image default; validated pre-contact:
  no empty or >4 KiB arguments). Every created container is removed via
  `t.Cleanup` on a detached bounded context, registered immediately
  after creation; state polling uses a ticker + `select` (the arch guard
  forbids `time.Sleep` in tests). The test image (`alpine:3.23`) is
  resolved at runtime and pinned by the adapter — no hardcoded digest
  to go stale.

## As-built: daemon-backed repeated core serialized (M5 B1 follow-up)

The repeated-core step ran the pure packages and the three daemon-backed
packages concurrently; under `-count=5` they saturated one daemon, and
`TestExecutionHardenedCommandsIntegration` lost its final bounded inspect
(`integration_test.go:182`, `Kind:INSPECT_FAILED` then, in the earlier flake,
`Kind:TIMEOUT`) in two independent runs — `49687177225` (pre-M5) and the first
attempt of `49713776523`. The repeated-core step now keeps the pure packages
in parallel and runs the three daemon-backed packages
(`internal/oci`, `internal/sandbox`, `internal/execution`) serialized with
`-p 1` in their own step. Coverage is identical — no test was removed, no
count was lowered, no retry was added — only the schedule changed.

## As-built: trusted-service path extensions (M5 B1)

The per-run PostgreSQL service (ADR 0013) needs three things the sandbox
path never did: ordered environment variables, bounded tmpfs mounts, and
identification labels; plus a way to learn the container's address on the
per-run bridge. All are **additive** — the frozen OCI taxonomy and every
existing field keep their meaning, and the sandbox consumer sets none of
them.

- **`ContainerSpec.Env`** — ordered `NAME=value` entries. Names are
  POSIX-shaped, duplicates are refused (the daemon silently keeps the
  last), values are printable and ≤4 KiB, and the whole set is capped at
  32 entries / 16 KiB. A value can be a credential, so no error or call
  log ever renders an entry: the constraint is enforced by test with a
  canary value in the environment.
- **`ContainerSpec.Tmpfs`** — `TmpfsMount{Path, SizeBytes, Mode, UID,
  GID}`. Paths must be clean, absolute, non-root, non-overlapping (an
  overlap makes mount order significant); sizes are positive and ≤1 TiB;
  mode is an explicit octal string; owner is explicit so an unprivileged
  image user can write. The adapter renders
  `rw,nosuid,nodev,noexec,size=…,mode=…,uid=…,gid=…`, so a tmpfs can
  never be executable.
- **`ContainerSpec.Labels` / `NetworkOptions.Labels`** — identification
  only: lowercase key alphabet, ≤16 entries, bounded keys and values. The
  adapter clones them into the daemon request; nothing consumes them for
  control flow.
- **`State.NetworkAddress`** — the container's IP on its **single**
  attached network. Zero or multiple attachments report the empty string:
  an address that cannot be attributed to the per-run bridge must not be
  guessed. The Docker adapter reads
  `NetworkSettings.Networks`, and the fake scripts the same value for
  consumer tests.
- **`FakeRuntime` scaffolding** — `CreatedSpec(ref)` returns the exact
  spec a fake container was created from (assert environment/tmpfs/labels
  without a daemon), and `NetworkAddress` + `SetState` model the single
  attachment and later state transitions. Neither is imported by
  production code.
- **Connectivity probe.** `TestInternalBridgeHostConnectivityIntegration`
  is the real-Docker gate for ADR 0013's provisional transport: create an
  internal bridge, start a listener container on it, read the address
  from `Inspect`, dial that address from the host process, and assert the
  container's greeting arrives. No port is published. It is registered in
  the existing `OCI integration tests (real Docker)` step by the
  `Integration` name filter; locally (no daemon) it skips with the
  written prerequisite, and CI's result decides whether ADR 0013 stands
  or must be amended before the service is written.

## As-built: strict digest-pinned image validation (audit remediation Step 5)

The audit found the image-pinning gate was a substring check: every
contract that "required a digest-pinned image" only tested
`strings.Contains(image, "@sha256:")`, so `name:tag@sha256:...`, a
truncated or uppercase digest, a sha512 pin, surrounding whitespace, or a
non-normalized repository all passed. The pin — the one thing that makes a
container reproducible and its image tamper-evident — was not actually
enforced. Step 5 replaces every loose check with one strict canonical rule
and makes the Docker adapter verify the facts it returns.

### The canonical rule (`oci.IsPinnedImageReference`)

A pinned image reference is accepted only as
`<normalized lowercase repository>@sha256:<64 lowercase hex>`, with no
tag, no surrounding text, and no control characters. The predicate is
exported (`oci.IsPinnedImageReference`) so every consumer boundary — the
container spec, the sandbox policy, the evidence record — enforces exactly
one rule instead of three drifting substring checks. It is built on
`distribution/reference`'s `ParseNormalizedNamed` (already a direct
dependency; no new module): a reference is canonical only if it already
equals its own normalization, so `alpine`, `library/alpine`,
`docker.io/alpine`, and `index.docker.io/...` are all refused in favour of
`docker.io/library/alpine`. `name:tag@digest` is refused by rejecting any
parsed reference that also implements `Tagged`; the digest is then checked
to be exactly `sha256:` plus 64 lowercase hex (the old check accepted
uppercase via `hex.DecodeString`).

The rule is enforced in three places, all pre-daemon-contact and all
`INVALID_SPEC`:

- `ResolvedImage.Validate` now requires a canonical reference that matches
  its `Digest`, a lowercase sha256 digest, and a well-formed platform
  (OS and Arch mandatory, Variant optional, each a bounded lowercase
  token).
- `ContainerSpec.Validate` requires the spec image to be a canonical pin.
- `sandbox.Spec.Validate` and `domain.ExecutionEvidence.Validate` enforce
  the same rule; `domain` re-implements it stdlib-only (its import
  allowlist forbids importing `oci`), as a strict subset of the OCI grammar
  documented in `internal/domain/image.go`. The two mutation tables are
  kept in lockstep.

### The adapter verifies what it returns

`DockerRuntime` no longer trusts the daemon's answers:

- `ResolveImage` validates the requested platform before any daemon
  contact and refuses a descriptor digest that is not lowercase sha256.
- The index path reads the child digest from `RepoDigests` but selects the
  entry whose repository matches the resolved one (`selectRepoDigest`),
  failing closed: any malformed entry — even one for another repository —
  fails the whole resolution rather than being silently skipped.
- The inspected platform is reconciled against the request
  (`reconcileInspectedPlatform`): a daemon that reports a conflicting
  platform is `PLATFORM_MISMATCH`, a malformed report is `PULL_FAILED`, and
  an empty report is only accepted when the caller asked for a specific
  platform. The adapter never overwrites the inspected platform with the
  request anymore.
- Every returned `ResolvedImage` is validated before it leaves the
  package.

Falsification probes confirmed each guard: neutering `IsPinnedImageReference`
fails the canonical-pin and resolution tables; first-entry-wins repo-digest
selection pins the wrong repository's digest; ignoring the inspected
platform drops the `PLATFORM_MISMATCH` refusal. Real-Docker coverage
(`TestDockerResolvePinsCanonicalReferenceIntegration`) proves the canonical
pin and pinned re-pull against a live daemon in CI.
