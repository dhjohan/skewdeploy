## Summary

<!-- What changed and why this is a coherent, reviewable unit. -->

## Plan or ADR linkage

<!-- Link the approved milestone or ADR. If none, explain why this PR is guardrail-only. -->

## Verification

<!-- Replace placeholders with exact commands and copy the observed output or CI URL. -->

- [ ] `gofmt -l .`
- [ ] `go vet ./...`
- [ ] `go test ./... -count=1`
- [ ] `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run --timeout 10m`
- [ ] `go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...`
- [ ] `go run github.com/zricethezav/gitleaks/v8@v8.30.1 dir --no-banner --verbose --redact --exit-code 1 --config .gitleaks.toml .`
- [ ] `git diff --check`

## Security and privacy review

- [ ] No credentials, tokens, `.env` values, or complete DSNs are added.
- [ ] No untrusted instruction path is introduced.
- [ ] Public failure text, examples, and docs are safe for a public repository.
- [ ] Dependencies were verified and locked.

<!-- Paste observed results, not summaries. -->

## Rollout and rollback

<!-- For runtime-affecting changes, describe rollout order and rollback. -->

## Definition of done

- [ ] Documented commands were run; failures are shown and fixed.
- [ ] Tests cover new invariants and falsification cases.
- [ ] CI registration is present.