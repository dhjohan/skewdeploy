# ADR 0001 — Tier 0 read-only diff gate contract

- Status: accepted for M0A
- Date: 2026-12-10

## Context

The first useful product capability must tell an agent or CI whether a change
touches database schema paths without running containers, databases, or ORM
tooling. The gate must be fast, stateless, read-only against the target
repository, and incapable of emitting a compatibility verdict.

## Decision

Add a stateless CLI command:

```bash
skewdeploy gate --repo . --format json
```

The command reads Git status through a bounded, read-only process boundary and
classifies repository-relative paths against a deliberately small raw-SQL
directory set:

```text
migrations/**/*.sql
db/migrations/**/*.sql
database/migrations/**/*.sql
schema/**/*.sql
sql/migrations/**/*.sql
```

Matching is case-sensitive in Git path space and content-independent.

## Report contract

```json
{
  "schemaVersion": "skewdeploy.diff-gate.v1",
  "status": "RUN_REQUIRED",
  "changedSchemaPaths": ["db/migrations/004_add_users.sql"],
  "truncated": false
}
```

Statuses:

| Status | Meaning | Exit code |
|---|---|---:|
| `RUN_REQUIRED` | Completed evaluation found schema-touching paths; a later tier is required | 0 |
| `SKIPPED_NO_SCHEMA_TOUCH` | Completed evaluation found no configured schema path changes | 0 |
| `ERROR` | Evaluation could not complete safely | 2 |
| `CANCELLED` | Evaluation was interrupted | 130 |

`RUN_REQUIRED` and `SKIPPED_NO_SCHEMA_TOUCH` are execution statuses, not
compatibility verdicts. The report has no `PASS` field and no skew verdict
field. Infrastructure failure can never be serialized as success.

## Read-only Git boundary

M0A uses fixed argument arrays only:

```bash
git --no-optional-locks -C <dir> rev-parse --is-bare-repository --is-inside-work-tree --show-toplevel
git --no-optional-locks -C <dir> ls-files -z -- .gitmodules
git --no-optional-locks -C <dir> status --porcelain=v2 --untracked-files=all --ignore-submodules=all -z
```

with `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, and `LC_ALL=C`, plus
explicit disabling of fsmonitor, untracked cache, and index preload.

The implementation must not use a shell, hooks, aliases, network operations,
external diff drivers, credential helpers, worktrees, temporary indexes,
checkout, stash, reset, or ref updates. It must not bypass Git
`safe.directory` protection.

Unsupported repositories, including bare repositories and repositories with
`.gitmodules`, return explicit errors. Unresolved conflicts return
`UNRESOLVED_CONFLICT`.

## Bounds and safety

- Combined Git output is bounded at 8 MiB.
- Reports carry at most 1024 schema paths and expose `truncated`.
- Paths are repository-relative, canonical, slash-normalized, and validated
  against absolute paths, `..`, NUL, and control characters.
- JSON escapes HTML by default.
- Diagnostics are bounded, control-stripped, scanned for credential shapes by
  `internal/redact`, and redact the local repository directory. Raw wrapped
  causes remain internal and are never copied into public report messages.
- The gate reads paths only; it never reads migration or `.env` contents.

## Layering

```text
cmd/skewdeploy -> internal/cli -> internal/diffgate -> internal/domain
                                          \-> internal/source
```

`internal/domain` imports no I/O or external-process packages.
`internal/source` is the only M0A package that executes Git. It and the
snapshot boundary may import the pure `internal/redact` package to sanitize
public diagnostics; this does not widen the process or I/O boundary.

## Non-goals

- ORM detection for Prisma, Drizzle, Alembic, or Goose.
- Migration content parsing.
- Durable run IDs, ledgers, leases, or heartbeats.
- Docker, PostgreSQL, sandboxes, lock probes, runtime cells.
- `PASS`, forward/backward skew, lock-hazard verdicts, MCP, hooks, or PR
  comments.

## Consequences

- The gate can be trusted as an input router, not as a safety verdict.
- Later tiers must preserve the rule that evidence and infrastructure status
  are not compatibility conclusions.
- ORM adapters and dirty-tree snapshots are separate milestones.
