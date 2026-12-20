# ADR 0013 — The per-run PostgreSQL service

## Status

Accepted (M5; gate closed). Defines the trusted database service: one PostgreSQL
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
+ PGDATA tmpfs
<= container memory limit
```

For M5, peak live clones are zero. The PGDATA tmpfs is bounded and
counts against the container limit together with the formula: the sum
above must fit the limit, not each term alone. M6b supplies the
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
The `pgx` handshake against the real server is now covered by B3's
real-Docker gate below; non-Linux hosts remain out of scope for M5.

## As-built: the service implementation (B2)

`internal/database` now implements `Start` per the 11-step order above:
validate → generate three credentials → pull the digest-pinned image →
record `network:` then `container:` (depending on the network) before
creating them → internal bridge → container → readiness → roles and grants →
catalog + privilege verification → non-secret `ServiceInfo` plus the two
DSNs. A failure after start stops the container with a bounded detached
context and never removes anything; no partial `Service` is ever returned,
and no error carries statement text or a credential (proven by extracting
the interpolated passwords from the recorded DDL in tests). SQL runs through
`database/sql` with `pgx/v5` stdlib behind a small `Session` seam. Unit
tests cover every path against fakes; the real-PostgreSQL evidence is recorded
in "As-built: the real-Docker gate (B3)" below.

Decisions the contract left open, resolved here:

- **Maintenance database.** The bootstrap superuser connects only to the
  `postgres` maintenance database, created out of band by one unexported DSN
  constructor; public `BuildDSN` still admits only `db_seed_stage`, so no new
  public DSN surface appeared. Grants run in the *migrator* session (it owns
  the run database and may alter its own default privileges), and
  `REVOKE CONNECT ON DATABASE postgres FROM PUBLIC` — the only effective way
  to deny a role access it holds via `PUBLIC` — keeps `app_runtime` out of the
  maintenance database.
- **Container posture (verified on Linux CI by B3).** Image-default user and
  the daemon's default capability set, read-only rootfs, `no-new-privileges`, two
  root-owned tmpfs mounts (`PGDATA`, `/var/run/postgresql`) chowned by the
  entrypoint, no binds, no published ports. The real image starts and serves
  under exactly this posture (see "As-built: the real-Docker gate (B3)"): no
  spec change, no `CapAdd`, no writable path beyond the two tmpfs mounts.
- **Credential delivery.** Only the bootstrap password enters the container,
  via `POSTGRES_PASSWORD` env; it is therefore visible in `docker inspect` to
  anyone with socket access, which is this design's existing trust boundary.
  The migrator and app_runtime credentials never enter the container config.
  A tmpfs secret file was considered and rejected: a tmpfs is an empty
  directory at start, the runtime contract has no file-injection surface, and
  bind-mounting a host directory would put the credential on host storage
  *and* a host path in the inspect output. Removing it from `docker inspect`
  altogether needs an ADR 0010 amendment and is out of scope.
- **Readiness.** `SELECT 1` as the superuser on the maintenance database,
  probed on the injected poll gate with a 5s per-attempt bound. A transport
  failure or `57P03` retries; `28P01`/`28000`/`3D000` fail fast (`NOT_READY`);
  an exited container is `NOT_READY`, a deadline is `TIMEOUT`, a cancel is
  `CANCELLED`. A running container with no attributable address fails fast —
  the address is assigned at attachment, so its absence is a spec violation,
  not a race — and no DSN is ever composed from an empty address.
- **Bootstrap retention.** `Service` keeps the bootstrap DSN in an unexported
  field with **no accessor**, so M6b's server-admin surface has a path to
  superuser access without M5 exposing a third DSN. Rendering is redacted by
  explicit `String`/`GoString` on `Service` because `fmt` cannot invoke a
  DSN's redaction on unexported fields reached by reflection; a test pins
  every rendering path.
- **Dependency.** `github.com/jackc/pgx/v5 v5.13.0` (MIT), pinned exactly;
  transitives are `pgconn`, `pgpassfile`, `pgservicefile`, `puddle/v2`,
  `golang.org/x/sync`, `golang.org/x/text`. `govulncheck` reports no reachable
  vulnerabilities.

## As-built: the real-Docker gate (B3)

`internal/database/integration_test.go` starts the service against a real
PostgreSQL server on a real daemon, on Linux CI only (Docker Desktop is out
of scope; the fixture skips with a written reason where no daemon exists).
Two fixtures, unique run ids, registered in the dedicated "OCI integration
tests (real Docker)" step and in the serialized daemon-backed repeated step
(`go test ./internal/database -run Integration -count=1` / `-count=5 -p 1`);
the unit and race steps skip `Integration`, and `AGENTS.md` carries the same
commands.

`TestDatabaseServiceRealPostgresIntegration` proves, on one lifecycle: the
digest-pinned pull of `docker.io/library/postgres:17` (digest resolved by the
ADR 0010 double resolution; the reference is the pure `name@digest` form),
the full Start path (internal bridge, spec, readiness over `pgx`), the
independent identity verification through the returned DSNs (a post-start
table created by `db_migrator` is readable and writable by `app_runtime`
through default privileges; `CREATE TABLE` / `CREATE ROLE` / `DROP TABLE`
from `app_runtime` fail with SQLSTATE `42501`; connecting to the `postgres`
maintenance database as `app_runtime` fails with SQLSTATE `42501`), and
verified close (both resources not-found afterwards; 2 verified removals, 0
close failures, 1 close-finished event).
`TestDatabaseServiceFailureLeavesStoppedContainerIntegration` proves the
failure path: an image with no server (`alpine:3.23`) yields `NOT_READY`, a
stopped-but-present container (never removed by the service), and one
verified `Manager.Close` removing both resources.

Posture verdict: **confirmed, no change required.** The official image runs
under the B2 spec as written — image-default user, default capability set
(`CHOWN`/`SETUID`/`SETGID` suffice), read-only rootfs, two root-owned tmpfs
mounts chowned by the entrypoint, `no-new-privileges`, 512 MiB limit — and no
writable path, capability, or bind was needed. The first contact with the
real image surfaced exactly one defect, in the test itself: the resolved
image reference is the pure `name@digest` form
(`docker.io/library/postgres@sha256:…`), not `name:tag@digest`; the assertion
was corrected. `Start` itself succeeded on that first contact, including the
full readiness probe and identity verification.

Falsification probes (both executed on the PR branch; the tree was restored
byte-identical afterwards):

- probe 1 — `REVOKE CONNECT ON DATABASE postgres FROM PUBLIC` removed (unit
  expectation updated to match). The unit suite passed its half; the
  real-Docker gate failed at the independent maintenance-lockout assertion
  (`maintenance lockout: "connect to the postgres maintenance database"
  succeeded, want SQLSTATE 42501`; run `50130458333`, job `154576069339`,
  step "OCI integration tests (real Docker)").
- probe 2 — `ALTER DEFAULT PRIVILEGES … TABLES … GRANT SELECT, INSERT,
  UPDATE, DELETE` removed (unit expectation updated to match). The gate
  failed inside `Start` at the privilege probe
  (`verify-privileges: the application role could not read the probe table`,
  `PRIVILEGE_MISMATCH`, SQLSTATE `42501`; run `50132390283`, job
  `154582932035`).
- The gate passed green before and after the probes (`Verify` 6m13s, run
  `50126834304`: real-Docker step `ok internal/database 8.054s`; daemon-backed
  step `ok internal/database 16.139s` at `-count=5`; unit and race steps skip
  `Integration`).
- The merged main branch also passed the full gate and was green at
  `06ff3e5` (CI run `50147283042`, job `154635218595`): real-Docker step
  `ok internal/database 13.503s`; daemon-backed step
  `ok internal/database 36.580s` at `-count=5`; race step
  `ok internal/database 1.070s`.

Not covered (unchanged from B2): Docker Desktop and non-Linux hosts; clone
sizing (M7/ADR 0015); migrations (M6a). The `pgx` handshake against the real
server — B1's explicitly uncovered item — is now exercised by this gate.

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
