# ADR 0013 — The per-run PostgreSQL service

## Status

Accepted (M5). Defines the trusted database service: one PostgreSQL
server per run, its network, its identities, its credentials, its
readiness contract, and its cleanup boundary. The transport decision
(host-to-container IP, no published ports) is **confirmed** by the B1
connectivity probe (see "As-built: the B1 transport probe" below); it
is no longer provisional.

## Context

M2–M4 built the trusted half of the runtime: a daemon-neutral OCI
contract (ADR 0010), a hardened sandbox policy for untrusted workloads
(ADR 0011), and controlled execution with bounded evidence (ADR 0012).
Every resource so far was recorded in the run ledger before creation and
removed only by `Manager.Close`'s verifier (ADR 0005).

M5 adds the first *trusted service*: a database that later tiers run
migrations against (M6a) and probe for lock hazards (M7). It differs
from an execution workload in four ways that shape every decision here:

- It is trusted. The official image's entrypoint, its bootstrap
  superuser, and its initialization are part of the design, not an
  adversary to sandbox away.
- It must be reachable by the host process. `pgx` runs in the
  skewdeploy process, not inside the container, so the transport has to
  cross the container boundary.
- It holds credentials. Three of them (bootstrap, migrator, runtime)
  exist; only two may ever leave the service, and none may be
  persisted, logged, or rendered into an error.
- It is long-lived relative to a command. It starts once per run, is
  used by several later steps, and is removed at close, not by the
  code that created it.

The gate for M5 is correspondingly narrower than M6b's: prove the
service is a correct, hardened, credential-isolated PostgreSQL peer —
not that any migration is compatible with anything.

## Decision

### One container and one internal network per run

`Service.Start` creates exactly one container and one bridge network,
both named deterministically from the validated run id:

```text
network:   skewdeploy-db-net-<runID>
container: skewdeploy-db-<runID>
```

Both names are ledger identities (`network:<name>`,
`container:<name>`), so they must be stable across processes: the
close verifier re-inspects them by name after a crash. The container
depends on the network, so cleanup removes the container first.

The network is internal (no egress). The only peers are the database
and whatever later tiers attach; nothing in the run reaches the
internet through it.

### Image identity

The image reference is caller input (a tag such as
`docker.io/library/postgres:17`), resolved through the existing
`Runtime.Pull`, which performs the ADR 0010 double resolution and
returns a digest-pinned `ResolvedImage`. **No digest is hardcoded**:
a pinned digest in source is a stale pin waiting to fail, and the
resolution procedure already detects a moved tag as `DIGEST_MISMATCH`.
The container is created from `ResolvedImage.Reference`, never from
the tag.

The target platform is explicit and must be Linux: the transport
decision below is a Linux-host property, and a non-Linux container
could not be reached the same way. The platform reaches the runtime as
part of the request rather than defaulting inside the service.

### Transport: no published ports, direct host-to-container IP

The service publishes **no host port**. The container attaches only to
its per-run internal bridge, and the host process dials the container's
address on that bridge:

```text
host process ──► bridge (internal) ──► container:5432
```

`oci.State` gains the container's single attached-network address, and
the service composes the DSN from it. This is the narrowest transport
that satisfies the no-port gate:

- no host port is opened, so no other process on the host can reach
  the database;
- the address is only valid on the per-run bridge, so the database is
  not reachable from any other run's network;
- the runtime contract does not grow a generic exec or port-publish
  surface for one service's convenience.

**The assumption is that a Linux host can dial a container IP on an
internal bridge directly.** Docker attaches the host to the bridge, so
this is expected to hold; it is not assumed silently. B1 commits a
connectivity probe to the real-Docker integration suite: create an
internal bridge, start a listener container, inspect its address, dial
it from the test process, and prove the dial succeeds and the peer is
the container. If that probe fails on Linux CI, this ADR is amended
before the service is written. The fallback is **not** a silent port
publish. **Confirmed** — see "As-built: the B1 transport probe" below.

Docker Desktop is explicitly out of scope for M5: its daemon runs in a
VM, container IPs are not host addresses, and the supported execution
host is Linux. Local development on Docker Desktop may run every other
suite; the database integration fixture states its prerequisite.

### SQL client: `pgx/v5` through `database/sql`

The service talks SQL through `database/sql` with the `pgx/v5` stdlib
driver. `database/sql` gives one small interface the tests can fake
without a daemon, and pgx is the maintained driver for the PostgreSQL
features M6a/M7 will need (SQLSTATE inspection, `pg_locks` polling).
The dependency is added in the implementation step after verifying its
stable module path, ownership, license, and security posture, and is
pinned exactly with `go.mod`/`go.sum` in the same PR.

DSNs use `sslmode=disable`: the peer is a per-run container on an
internal bridge, there is no certificate authority to verify against,
and the official image does not enable TLS by default. This is a
recorded decision, not an oversight — the transport is isolated by the
network, and the credential never crosses a shared medium.

### Readiness is a SQL response, not a running container

A running container is not a ready database. The official image starts
a temporary initialization server during `initdb`, which listens only
on the container's Unix socket and is then shut down; treating
container-running as readiness would race exactly that window and
would also accept a server that is up but not accepting TCP.

Readiness is therefore: inspect the container is running **and** a
`SELECT 1` over TCP succeeds under the caller's deadline. Polling uses
the injected wait gate (the executor's pattern), so tests advance
deterministically and no test sleeps. A container that exits during
readiness is a classified failure, never a timeout.

### Identities and privilege separation

The service fixes three names. They are constants, not caller input:

```text
db_migrator     owns DDL: schema, tables, sequences, indexes
app_runtime     DML only: SELECT/INSERT/UPDATE/DELETE
db_seed_stage   the initial database, owned by db_migrator
```

Both roles are created `NOSUPERUSER NOCREATEDB NOCREATEROLE
NOBYPASSRLS`. Public `CREATE` on the database and `public` schema is
revoked. `app_runtime` gets `CONNECT`, `USAGE`, and DML on objects
created later by `db_migrator` through default privileges — so a table
created after the service starts is already usable by the runtime and
still not creatable by it. The bootstrap superuser is used only to
create roles and the database; its credential never leaves the
service.

The identity model is *verified*, not assumed: after setup, the
service queries the catalogs for the role flags and attempts the
privilege boundary through the returned DSNs before returning them.
A mismatch is a startup failure, never a service with a warning.

### Credentials

Three credentials are generated with `crypto/rand` over a restricted
alphanumeric alphabet, so no DSN requires percent-encoding and no
credential can contain a character that changes SQL or URL parsing.
They are held in a wrapper whose `String`, `GoString`, `MarshalJSON`,
and formatting verbs all render a fixed placeholder; reading the
plaintext requires an explicit `Reveal()` call, so any accidental
rendering is visibly wrong in review and caught by tests.

Only two DSNs are exposed: migrator and app runtime. They are returned
in memory and are never persisted: no DSN, password, or bootstrap
credential appears in the run record, the event ledger, a ledger
entry, a classified error, or a log line. Evidence about the service
is non-secret by construction — names, image identity, platform,
database name, timestamps, and byte bounds.

### Storage and memory

PostgreSQL's data directory lives on a bounded tmpfs, never on a host
bind: the sandbox contract already rejects writable mounts, and a
tmpfs keeps the run's data ephemeral by construction. Docker counts
tmpfs pages against the container's memory limit, so the memory bound
is a formula rather than a guess:

```text
server overhead
+ shared_buffers
+ peak live clone memory
+ WAL slack
<= container memory limit
```

For M5, peak live clones are zero. The tmpfs size is bounded
independently and may not exceed the container limit. M6b supplies the
clone term from measured values, and ADR 0015/M7 records the final
measured numbers; **M5 does not invent clone sizes**. Every term is
validated for non-negativity and the sum for overflow before any
daemon contact.

### Lifecycle and cleanup

Startup order is the ADR 0005 ordering applied to two resources:

1. validate the request and memory model;
2. generate credentials;
3. resolve and pull the image;
4. record `network:<name>`;
5. create the network;
6. record `container:<name>` depending on the network;
7. create the container;
8. start it;
9. wait for SQL readiness;
10. create and verify the identities;
11. return non-secret service information plus the two DSN accessors.

Before the first ledger write, a failure creates nothing. After it, the
durable entry stays for `Manager.Close`; the service never removes a
container or a network itself, exactly as the executor never removes.
If the server started and a later step fails, the service stops it
(bounded, detached) so it does not keep running until close, but it
does not remove it. The service never writes the run's terminal
outcome and never reads it.

### Layering

```text
database → {domain, oci, redact} + pgx/v5 (implementation step)
```

The service does not import `internal/run`: recording goes through an
injected `Recorder` equivalent to `Manager.RecordResource`, and close
composition stays with the caller. It imports `redact` so every string
that could carry daemon or SQL text is bounded before it reaches an
error.

### Out of scope

No migrations, seeding, template freezing, or cloning (M6b); no matrix
cells or verdicts; no CLI surface; no durable DSNs; no application
workloads. The service returns a usable peer and says nothing about
whether any schema is compatible with anything.

## As-built: the B1 transport probe

`TestInternalBridgeHostConnectivityIntegration`
(`internal/oci/docker_integration_test.go`) creates an internal bridge,
starts an `alpine:3.23` listener container attached to it, reads the
container's address from `Inspect`, and dials it from the host process.
The test asserts the network reports `internal: true`, the state reports
an address on exactly one attachment, the TCP dial succeeds, and the
container's greeting arrives intact over that connection. No port is
published, in the spec or on the wire.

The probe's first CI appearance failed for an unrelated reason: its
fixture network shared the name `skewdeploy-itest-bridge` with the
sandbox integration fixture, so the internal/oci package lost the create
race in the shared real-Docker daemon (run `49709456250`, `main`). Fixture
names are namespaced per package since the as-built fix (#50), and the
comment next to the names records the rule.

Transport result: **confirmed** (run `49713776523` on
`fix/m5-probe-fixture-name`: `Verify` → `OCI integration tests (real
Docker)` → `ok	github.com/dhjohan/skewdeploy/internal/oci	21.184s`; the
same probe ran five times in `Repeated core tests`,
`ok	github.com/dhjohan/skewdeploy/internal/oci	97.639s`). A Linux host dials
a container IP on an internal bridge with no published port; the assumption the
DSN composition rests on holds on CI hardware. The probe remains a permanent
regression gate: a future daemon or platform change that breaks
host-to-container dialing fails CI before any migration result depends on it.
Not covered by this result: the `pgx` handshake against the real server
(B3's real-Docker gate) and non-Linux hosts (out of scope for M5).

## Rejected alternatives

- **Publishing a host port.** It is the simplest transport and the
  worst boundary: the port is reachable by every local process, and
  the "no ports" gate would become a documented lie. A fallback that
  publishes a port must be an ADR amendment, not a quiet change.
- **Executing `psql` inside the container.** The daemon API has no exec
  in this contract, and adding one for one service widens the runtime
  surface and the failure taxonomy (ADR 0010 is closed). It also makes
  readiness a container-state question again.
- **A hardcoded image digest.** A digest in source is stale the moment
  the tag is re-pushed, and the existing double resolution already
  turns a moved tag into a classified mismatch.
- **A host bind mount for PGDATA.** It contradicts the sandbox's
  no-writable-mount rule, leaves data on the host, and makes cleanup
  unverifiable. tmpfs is bounded, ephemeral, and counted.
- **Returning DSNs as plain strings.** A `string` renders in every
  `%v`, every log line, and every test failure. The wrapper makes
  leakage a visible code smell instead of an accident.
- **Creating the schema or seeding data now.** Seeding and template
  freezing belong to M6b, where the migration engine defines what
  "seeded" means; doing it here would freeze a shape before its
  consumer exists.
- **Treating `pg_isready` or a container health check as readiness.**
  The official image's temporary init server makes both ambiguous, and
  neither proves the host can reach the server the way `pgx` will.

## Consequences

- M6a composes the service with the migration engine and never touches
  a daemon directly.
- The close verifier already understands `container:` and `network:`
  keys, so M5 adds no cleanup code path — only correct recording.
- The B1 connectivity probe is a permanent regression test: if a future
  daemon or platform change breaks host-to-container dialing, CI fails
  before any migration result depends on it.
- Adding a role, a database, or a credential means extending the
  identity verification and its tests together; the verification is
  the contract, not the SQL that sets it up.
