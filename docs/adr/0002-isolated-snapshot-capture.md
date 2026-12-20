# ADR 0002 — Isolated base and dirty-tree snapshot capture

- Status: accepted for the M0B deliverable
- Date: 2026-12-10

## Context

Later tiers need reproducible base and HEAD source trees. The source repository
is untrusted: it may contain dirty working-tree changes, credentials, filters,
attributes, symlinks, submodules, and concurrent edits. Capture must not mutate
the source repository and must fail closed.

## Decision

Add:

```bash
skewdeploy snapshot --repo DIR --base REF --out PARENT
```

The command creates an isolated snapshot directory beneath an existing parent
outside the target repository:

```text
<snapshot-id>/
├── manifest.json
├── objects/
├── index
├── wt-base/
└── wt-head/
```

- `wt-base` is materialized from `git merge-base <base> HEAD`.
- `wt-head` is a synthetic tree built from tracked, staged, unstaged, and
  eligible untracked files.
- Synthetic objects are written only to the snapshot-local object directory via
  `GIT_OBJECT_DIRECTORY` plus `GIT_ALTERNATE_OBJECT_DIRECTORIES` pointing at the
  original object database.
- Synthetic index state is written only to the snapshot-local `GIT_INDEX_FILE`.
- The original HEAD, refs, index, object database, configuration, worktrees, and
  working-tree files are not modified.

## Git protocol

Fixed argument arrays only, always prefixed with:

```text
-c core.fsmonitor=false
-c core.untrackedCache=false
-c core.preloadIndex=false
--no-optional-locks
-C <repo>
```

with `GIT_OPTIONAL_LOCKS=0`, `GIT_TERMINAL_PROMPT=0`, and `LC_ALL=C`.

Used commands:

```text
git rev-parse --verify <ref>^{commit}
git merge-base <base>^{commit} HEAD^{commit}
git rev-parse --path-format=absolute --git-dir --git-common-dir --git-path index
git ls-tree -r -z --full-tree <tree>
git cat-file blob <oid>
git ls-files --stage -z
git ls-files --cached --others --exclude-standard -z
git hash-object -w --no-filters --stdin
git update-index -z --index-info
git write-tree
git hash-object --no-filters -- <original-index>
git count-objects -v
```

`git add` is intentionally not used because clean filters can execute
repository-defined commands. `git archive` is intentionally not used because
`export-ignore`/`export-subst` attributes can change materialized content.

## Credential and path policy

The following are excluded before content is read, at any depth and
case-insensitively:

```text
.env
.env.*
*.pem
*.key
*.p12
*.pfx
*.jks
id_rsa
id_ed25519
```

Paths are validated as canonical repository-relative slash paths. Absolute
paths, `..`, backslashes, NUL, and control characters are rejected. Symlinks,
gitlinks/submodules, and non-regular files are unsupported errors. Filesystem
access uses `os.OpenRoot` so snapshot writes and repository reads cannot escape
their intended roots.

## Bounds and failure behavior

Defaults:

- 10,000 files per tree.
- 16 MiB per file.
- 256 MiB per tree.
- 8 MiB bounded Git output.
- 5 minute CLI capture timeout.

Failures use stable kinds including `INVALID_BASE`, `BASE_NOT_FOUND`,
`EMPTY_REPOSITORY`, `UNSUPPORTED_REPOSITORY`, `UNSUPPORTED_FILE_TYPE`,
`PATH_ESCAPE`, `CAPTURE_LIMIT`, `SOURCE_CHANGED_DURING_CAPTURE`,
`OBJECT_CAPTURE_FAILED`, `MANIFEST_WRITE_FAILED`, and `CLEANUP_FAILED`.

Cancellation, deadlines, unavailable Git, output limits, and repository errors
retain their infrastructure classifications through every snapshot wrapper;
output overflow becomes `CAPTURE_LIMIT`. `EMPTY_REPOSITORY` and
`BASE_NOT_FOUND` require an actual ref-resolution diagnostic, never merely a
failed command. Process failures remain distinct from malformed Git output.

If `HEAD`, the original index hash, or original object counts change during
capture, the run returns `SOURCE_CHANGED_DURING_CAPTURE` and removes only the
snapshot-created root. A failed capture is never reported as usable.

## Public report

```json
{
  "schemaVersion": "skewdeploy.snapshot.v1",
  "snapshotId": "skewdeploy-...",
  "baseRef": "origin/main",
  "baseCommit": "...",
  "headCommit": "...",
  "mergeBaseCommit": "...",
  "headTree": "...",
  "baseFiles": 12,
  "headFiles": 13,
  "excludedFiles": 2
}
```

The report never contains host paths, secrets, absolute temporary directories,
`PASS`, or a skew verdict. `baseRef` and rendered error diagnostics are
control-stripped, bounded, and scanned for credential shapes by
`internal/redact` before they reach the report, manifest, stdout, or stderr.
Raw wrapped causes remain available only to internal error inspection and are
never copied into public messages.

## As-built: diagnostic redaction ordering (audit remediation Step 6)

An audit found that bounding could run before the credential scan, which let a
credential that straddled a length bound survive as a severed fragment: the
truncation cut the credential shape in half, the scan no longer matched, and the
partial credential reached the output. The invariant is now scan-before-truncate
everywhere untrusted text is bounded.

- `redact.RedactBound` strips control characters, scans for credential shapes,
  and only then bounds. Bounding therefore only ever trims already-sanitized
  text, so a credential crossing a bound is redacted whole, never severed.
- The Git diagnostic boundaries route through the same rule instead of ad-hoc
  byte truncation: `sanitizeGitOutput` (Git stderr, bounded to 256 runes) and
  `truncateForError` (porcelain record fragments embedded in errors, bounded to
  80 runes) both call `redact.RedactBound`. This also makes them rune-safe — the
  previous byte slicing could split a multi-byte rune — and it redacts a
  credential before the bound rather than after.

Falsification: restoring truncate-before-scan in `RedactBound`, or the byte-slice
in `truncateForError`, makes the boundary tests fail with a surviving credential
fragment; the fix is restored and the suites are green.

## Non-goals

No durable run state, ledger, lease, heartbeat, Docker, PostgreSQL, migration
parsing, ORM adapters, lock probes, runtime cells, MCP, hooks, PR comments, or
compatibility verdicts.
