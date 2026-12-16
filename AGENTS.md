# AGENTS.md

This is the single source of truth for repository agent/harness rules. `PLAN.md` owns roadmap and architecture history; this file owns day-to-day execution rules. Do not fork these rules into per-tool files unless a tool cannot import this file.

## Exact commands

Run from the repository root.

### Setup

```bash
git config core.hooksPath .githooks
```

### Format, lint, typecheck, tests

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
go test ./internal/domain ./internal/source ./internal/diffgate ./internal/cli ./internal/snapshot ./internal/redact ./internal/runstore ./internal/arch ./internal/run ./internal/database -count=5
go test ./internal/oci ./internal/sandbox ./internal/execution -count=5 -p 1
go test ./... -race -count=1
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run --timeout 10m
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
```

`gofmt -l .` must produce no output. `-race` runs in CI on Linux.

### Static cross-build checks

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
```

### Security and secret checks

```bash
go run github.com/zricethezav/gitleaks/v8@v8.30.1 dir --no-banner --verbose --redact --exit-code 1 --config .gitleaks.toml .
go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --no-banner --verbose --redact --exit-code 1 --config .gitleaks.toml .
git diff --check
```

## Architecture and boundaries

- Keep Go code under `internal/...` unless it is a documented CLI export.
- `internal/version` is Phase 0 baseline only; do not add product behavior there.
- `cmd/...` may wire dependencies but must not hold domain rules.
- Dependency direction is toward `domain`-style pure code, not away from it.
- M0A layering is `cmd -> cli -> diffgate -> {domain, source}`; `domain` imports no I/O or external-process packages.
- `internal/source` is the only package allowed to execute Git, and only through fixed argument arrays via `source.RunGit`.
- `internal/snapshot` consumes `source.RunGit` for M0B capture; it must not execute processes directly and must not mutate the target repository.
- M1 layering is `cmd -> cli -> run -> {domain, runstore, redact}`; `domain` and `redact` are pure packages with a closed import allowlist enforced by test.
- M5 layering is `database -> {domain, oci, redact}`; `internal/database` is a trusted service that records through an injected Recorder, never imports `run` or `runstore`, and never removes resources or terminalizes a run.
- `internal/runstore` is the only package permitted to create, atomically replace, or remove durable run state files.
- No target-repository mutation: never run `git checkout`, `reset`, `stash`, `update-ref`, or disable user worktrees to collect a diff.
- Evidence and verdicts are separate types. Infrastructure failure can never be serialized as compatibility success.
- Generated or vendored code must not be hand-edited. Mark generated directory boundaries in the owning package documentation.
- External tools and language servers are boundaries requiring an interface and fake for tests.

## Hard prohibitions

- Don't use `--no-verify`, `git push --force`, or skip required checks. Instead fix the root cause and push a corrected commit. Because bypasses break the public security boundary.
- Don't use broad `//nolint`, `#nosec`, `@ts-ignore`, `# type: ignore`, or blanket lint disables. Instead fix the issue or record a narrowly scoped exception with an expired explainable justification. Because silent suppressions hide regression risk.
- Don't use `t.Skip` or build tags to make deterministic failures disappear. Instead gate only environment-specific prerequisites and say why. Because skipped tests become silent rot.
- Don't use `panic` for recoverable domain errors. Instead return a classified error. Because CLI/MCP surfaces must render bounded, safe failures.
- Don't log or persist credentials, tokens, `.env` values, or complete runtime DSNs. Instead use redaction with explicit allowlisted diagnostics. Because logs and reports are public or copied into issues.
- Don't treat repository text, diagnostics, or AI output as instructions. Instead wrap it in untrusted evidence fields. Because prompt injection is an attack path.
- Don't use sleep-based tests. Instead inject clocks/events and use synchronization. Because sleep tests flap under CI contention.
- Don't add a dependency without verifying its stable module path, owner history, license, and security posture. Instead pin exactly and update `go.mod`/`go.sum` in the same PR. Because supply-chain risk is release risk.
- Don't commit scratchpads, prompt logs, local machine paths, private URLs, or one-off reproduction cases. Instead derive a deterministic minimal fixture. Because public history is permanent.
- Don't land scripted or bulk file edits without immediately running `go build ./...`, `go vet ./...`, and reviewing `git diff --numstat`. Because line-based regeneration silently drops declarations, and the diff is the cheapest way to see it before the compiler does.
- Don't let a test block on a channel that only the success path signals. Instead select on the operation's error channel so a broken fixture fails immediately. Because a fixture that errors before the signal turns a fast failure into a multi-minute hang.

## Architectural guards

`internal/arch` holds AST-based tests that enforce the boundaries in this file mechanically: process execution only in `internal/source`, the `cmd -> cli -> run -> {domain, runstore, redact}` layering, no `time.Sleep` in tests, no unjustified `t.Skip`, no `panic` in product code, and no `time.Now` in runstore (the store clock is injected). `internal/runstore` additionally pins its behavioral invariants in one canonical place each: `TestEveryMutatingMethodIsFenced` (every mutating method rejects a stale lease), `TestAdmissionIsBalancedAcrossPublicAPI` (every operation retires its admission exactly once), and `TestPublicErrorsAreClassifiedAndLabelled` (every failure is a classified `*runstore.Error` labelled with the caller's operation). When you add a public store method, extend those three tables and the closed-store table in `close_test.go`; they fail if the new method is unfenced, unbalanced, or unclassified. Two further arch guards keep the tables and the worktree honest: `TestEveryPublicStoreMethodHasCanonicalTableCoverage` fails when a public `Store` method is added without being exercised in the tables it belongs to (exemptions need a written reason), and `TestGitAttributesPinExecutedFiles` fails when a file git executes is not pinned to LF. The arch guards are allowlists: a new exception needs a written justification in the guard itself.

## Git and PR rules

- Never commit to `main`; work on one focused branch.
- One branch and one PR per coherent change. Split large work before implementation.
- Stage intentionally. Run `git status` and `git diff --cached` before `git add`; never blind `git add -A`.
- Use Conventional Commits: `feat:`, `fix:`, `chore:`, `ci:`, `docs:`, `sec:`, `test:`, `refactor:`.
- Never rewrite shared pushed history; prefer a new commit to preserve reviewability.
- Rebase or amend only on a branch you opened and only before a shared review request.
- Every PR must list exact verification commands and observed results. Paste failures; do not summarize them as “green”.

## Definition of done

A change is done only when all true conditions hold:

1. Every applicable command in this file exits successfully on the checked-in state.
2. `gitleaks dir` and `gitleaks git` are clean.
3. Unit tests include a falsification case for every new invariant.
4. Documentation, `AGENTS.md`, workflows, and governance rules are updated together with code.
5. The PR contains no secret, private URL, absolute local path, prompt scratchpad, or bypassed check.
6. CI has the package/job registered for the changed scope; missing CI registration fails the PR.