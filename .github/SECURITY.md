# Security policy

## Reporting a vulnerability

Use [GitHub private vulnerability reporting](https://github.com/go-extras/goplsd/security/advisories/new)
for suspected security vulnerabilities. Include the affected commit or version,
operating system, reproduction steps, and expected impact. Redact credentials,
private repository contents, personal paths, and unrelated logs. Do not publish
sensitive reproduction details in a public issue before a fix is coordinated.

If private reporting is temporarily unavailable, open a public issue requesting
a private contact route without disclosing the vulnerability itself.

## Supported code

Security fixes are applied to the default branch. See the canonical
[development status](../docs/development.md#implemented-scope) for implemented
capabilities and release status. Supported release lines will be documented
here when introduced.

Dependency checks run in pull requests and on a weekly schedule using the pinned
`govulncheck`. They complement code review and boundary tests; they do not prove
that unexercised process, IPC, or workspace behavior is safe.
