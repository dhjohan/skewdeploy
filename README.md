# Skewdeploy

Skewdeploy is the public engineering repository for **skewsim**: rollout safety for schema-changing pull requests.

The goal is to catch common database migration skew *before* rollout by combining a fast diff gate, lock-hazard probes, sandboxed PostgreSQL execution, and bounded, reproducible evidence.

## Planned capabilities

- Tiered analysis:
  - Tier 0: sub-50ms diff gate for schema-touching changes.
  - Tier 1: lock-hazard probes against a database clone.
  - Tier 2: 2×2 runtime matrix comparing previous/previous, previous/current, current/previous, and current/current application and database states.
- Zero-destructive Git capture for dirty working trees.
- One ephemeral PostgreSQL server per run with CoW-style template cloning.
- Sandboxed application execution with explicit trust boundaries and no Docker socket exposure.
- Correlation between SQLSTATE failures, exact DDL statements, and query sites.
- Structured Markdown remediation recipes for expand/contract migration changes.
- Stateless CLI, MCP task integration, agent hooks, and GitHub PR reporting.

## Current status

This repository is initialized with the full engineering plan in [`PLAN.md`](./PLAN.md) and repository guardrails in [`AGENTS.md`](./AGENTS.md).

Phase 0 adds production-ready public-repository hygiene: exact CI commands, pinned tooling, secret scanning, governance files, and branch protection requirements. Feature implementation remains gated by explicit approval.

The plan document records the intended architecture, architectural decisions, milestone gates, failure modes, security boundaries, verification matrix, golden corpus, and engineering protocol.

`internal/version` is a minimal baseline package only. It is not product functionality.

## Roadmap summary

| Milestone | Outcome |
|---|---|
| M0 | Baseline contracts, CI skeleton, protected main |
| M1 | Durable run state, ledger, lease/heartbeat, shutdown path |
| M2 | OCI runtime and container lifecycle |
| M3 | Hardened sandbox and internal networking |
| M4 | Controlled execution and bounded evidence |
| M5 | Per-run PostgreSQL service and roles |
| M6 | Migration engine and runtime matrix |
| M7 | Lock-hazard probe and skew verdict engine |
| M8 | Stack adapters and dependency caching |
| M9 | CLI/hooks/MCP/GitHub harness |
| M10 | Deterministic golden corpus and fault-injection release gate |

See [`PLAN.md`](./PLAN.md) for the complete milestone gates and implementation details.

## Verification and security

Run the canonical verification and security commands from [`AGENTS.md`](./AGENTS.md) before opening a pull request.

Secret scanning runs locally through `.githooks/pre-commit` and in CI against both the working tree and complete Git history. Report security findings privately as documented in [`SECURITY.md`](./SECURITY.md).

## License

This repository is licensed under the Apache License, Version 2.0.

You may obtain a copy of the License at:

```text
http://www.apache.org/licenses/LICENSE-2.0
```

See [`LICENSE`](./LICENSE) for the full license text.

Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.