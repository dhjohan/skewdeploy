# ADR 0011 — Hardened sandbox compile and policy

## Status

Accepted (M3 Step B0). Defines how untrusted workloads become locked-down
containers: the `sandbox.Spec` policy surface, `Compile` into
`oci.ContainerSpec`, and the mutation-tested escape invariants that are
M3's gate.

## Context

ADR-8 draws asymmetric trust boundaries: untrusted code (N-1 and HEAD,
possibly LLM-authored) runs only in hardened sandboxes — no Docker
socket, no host credentials, no egress beyond the DB peer, bounded
resources — while trusted services run under a narrower policy. M2 built
the runtime boundary; M3 builds the policy layer that compiles a
workload description into a container spec that cannot be weaker than
the minimum, whatever the caller asked for.

## Decision

### Two layers

- `oci.ContainerSpec` (runtime contract) gained explicit hardening
  fields: `UID`, `ReadonlyRootfs`, `CapDrop`, `NoNewPrivileges`,
  `Binds`, `Network` (`none` | named bridge). Zero values are safe
  readings, never daemon defaults: empty network means `none`. The
  adapter maps them verbatim into `Config.User`, `HostConfig`
  (`ReadonlyRootfs`, `CapDrop`, `SecurityOpt: no-new-privileges:true`,
  `Binds`, `NetworkMode`). Spec validation rejects named users,
  unknown network modes, bridges without names, malformed capabilities
  and binds — all pre-contact, `INVALID_SPEC` from the frozen taxonomy.
- `internal/sandbox` is the policy layer above it. It imports only
  `internal/domain` and `internal/oci` (arch-registered).

### Policy minimum (validator)

`Spec.Validate` refuses, each as `INVALID_SPEC` and each mutation-tested:

- unpinned image (digest pinning is mandatory);
- missing, root (`0`, `0:0`), or named UID;
- zero or negative memory/CPU/PIDs bounds (bounds are mandatory);
- writable rootfs requested;
- any host bind, `AllowHostBind`, socket-mount allowance, or
  privileged request;
- `network none` naming a bridge, `internal-bridge` without a name,
  unknown network modes;
- empty command arguments.

### Compile

`Compile` validates, then emits exactly the locked shape: pinned image,
numeric UID, `CapDrop:["ALL"]`, `NoNewPrivileges:true`,
`ReadonlyRootfs:true`, no binds, explicit bounds, network `none` by
default or the named internal bridge. Compile never relaxes what the
caller asked for; it only ever tightens to the locked set. The compiled
spec is re-validated at the runtime layer before return.

### Mutation-tested invariants (the gate)

`TestPolicyMutationsAreRefused` derives each case from a valid baseline
by weakening exactly one input (unpinned image, root UID, socket mount,
host bind, privileged, writable rootfs, missing bounds, …). If a rule
is deleted, its row fails. Probes in the PR history confirm each guard.

## Rejected alternatives

- **Defaults in the runtime instead of the policy layer.** The adapter
  would have to guess intent. The split keeps `oci` daemon-neutral
  (explicit fields, safe zero readings) and puts every *policy* decision
  where the mutation table can see it.
- **Tracer-style runtime flags (`--privileged=false` style booleans).**
  Negative-ask fields (`AllowHostBind`, `Privileged`) exist precisely so
  the validator can name and refuse them; a compile that silently
  ignores a request hides caller bugs.
- **A per-caller escape hatch.** Any field that lets a spec skip the
  minimum reopens the boundary ADR-8 exists to draw. Relaxation, if ever
  needed, is a new ADR against a named threat, not a flag.

## As-built: per-run internal networks (Step B1)

`oci.Runtime` gained `CreateNetwork`/`InspectNetwork`/`RemoveNetwork`
with `NetworkOptions{Internal}`; the adapter creates bridge networks
with the Internal flag verbatim (a probe dropping it fails the mapping
test). The sandbox bridge name is `skewdeploy-run-<runID>`; workloads
default to `network none`, and only peers that must reach the DB join
the bridge (M5). The close verifier owns the `network:` ledger kind
with the same inspect/remove/re-inspect proof as containers and
volumes, so networks are removed in reverse-dependency order by
`Manager.Close`.

## As-built: ledger discipline (Step B2)

`Manager.RecordResource(ctx, runID, res)` is the public
record-before-create entry point: it reads the run's current lease,
refuses terminal runs (`TERMINAL_IMMUTABLE`) and nil contexts, and
delegates to `store.AddResource`, which enforces the fence, the
duplicate-key rule, and that dependencies already exist. Sandbox
resources are recorded network-first, then containers
(`DependsOn: [network key]`), then volumes; `Manager.Close` removes
them in reverse-dependency order with verifier proof — a probe that
returns success without recording fails all three record tests.

## As-built: real-Docker escape suite (Step B3)

`internal/sandbox/integration_test.go` exercises compiled workloads
against a real daemon, gated exactly like the oci suite (bounded ping
or skip with the allowlisted reason; arch guard entry added): no
egress on `network none`, peer-reachable-but-egress-blocked on the
internal bridge, no daemon socket in the workload, read-only rootfs
rejection, and unprivileged UID — each proven by an in-container exit
code, since the runtime has no log surface. CI's dedicated
`OCI integration tests (real Docker)` step now includes
`./internal/sandbox`; the general unit step still skips `Integration`.
Every created container/network is removed via immediately-registered
`t.Cleanup` on detached bounded contexts (network registered first so
containers are removed before it, LIFO).

## Consequences

- M4's controlled execution and M5's DB service build on `Compile`
  output; the per-run internal bridge (Step B1) attaches through the
  same `Network` field.
- The ledger discipline (record-before-create) is Step B2; the
  real-Docker escape suite is Step B3.
- Adding a hardening field means extending both the spec validation
  and its mutation row — the table fails until both exist.

## As-built: canonical image pin (audit remediation Step 5)

The sandbox policy's image rule was a substring check
(`strings.Contains(image, "@sha256:")`), which accepted `name:tag@digest`,
malformed digests, and non-normalized repositories. `Spec.Validate` now
enforces the single canonical rule exported by `oci.IsPinnedImageReference`
(see ADR 0010): a fully normalized `repository@sha256:<64 lowercase hex>`
with no tag and no surrounding text. The mutation table grew rows for the
newly refused shapes (tagged digest, short and uppercase digest, uppercase
repository, non-canonical `docker.io/<name>`, unnormalized short name,
trailing newline, sha512), and the control table adds a non-Docker-Hub
registry pin (`localhost:5000/team/app@...`) so the rule is not accidentally
Docker-Hub-only.
