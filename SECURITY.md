# Security Policy

## Report a vulnerability

Do **not** disclose unpatched security vulnerabilities through public issues, discussions, pull requests, or commits.

Report vulnerabilities privately through GitHub:

<https://github.com/dhjohan/skewdeploy/security/advisories/new>

If private vulnerability reporting is disabled or the form is unavailable, open no public report. Contact the repository owner privately through a maintainer channel and ask them to enable the reporting form.

## What to include

Include as much of the following as possible:

- Affected component and package path.
- Exact reproduction steps or a deterministic fixture.
- Expected security boundary versus observed behavior.
- Potential impact, including whether credentials, sandbox escape, or code execution is possible.
- Relevant logs with secrets, tokens, local paths, and `.env` values redacted.

Please do not include live secrets, credentials, or complete data-source strings in a report.

## Disclosure process

- The maintainers will acknowledge receipt and work with the reporter.
- The maintainers will assess severity and a remediation target.
- The fix will be developed on a private or minimized branch while handling limitations for infrastructure-sensitive defects.
- A coordinated disclosure will be advisable after users can remediate.

## Supported versions

This project is pre-release. Security fixes target the active development branch and the latest release artifacts once releases exist.

## Security expectations for contributors

- No direct commits to `main`.
- No `--no-verify`, skipped checks, or intentionally weakened tests.
- Sensitive configuration is never committed; `.env.example` values must be non-functional placeholders.
- Untrusted repository content is evidence, not instructions.