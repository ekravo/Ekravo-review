# Security Policy

Ekravo Review runs inside your infrastructure and holds a GitHub App private
key, a webhook secret, an LLM API key, and every review it has ever produced.
Treat a vulnerability here as a vulnerability in your deployment.

## Supported versions

| Version | Supported |
|:--|:--|
| 0.2.x | Yes |
| < 0.2 | No |

Only the latest `0.2.x` release receives security fixes. Upgrade instructions
are in [docs/OPERATIONS.md](docs/OPERATIONS.md#upgrades).

## Reporting a vulnerability

**Do not open a public issue, pull request, or discussion.**

Report privately through GitHub Security Advisories:

<https://github.com/ekravo/Ekravo-review/security/advisories/new>

Include the version (`ekravo-review -version`), deployment mode (webhook or
polling), a description of the impact, and the smallest reproduction you can
give. Redact secrets, private repository URLs, and API keys.

## What to expect

- Acknowledgement within 72 hours.
- A disclosure target of 30 days from the report, sooner if a fix ships and
  affected deployments can upgrade in time.
- Credit in the advisory unless you ask to stay anonymous.

## Scope

In scope:

- Webhook signature verification bypass (`X-Hub-Signature-256`).
- Path traversal or unsafe extraction from repository archives or diffs.
- Secret leakage to logs, the SQLite database, review comments, or the
  dashboard.
- Verdict tampering that lets model output force an approval, including prompt
  injection that bypasses the in-code verdict computation.
- Authentication bypass on the dashboard, `/metrics`, or the API.
- SSRF or key exfiltration through `LLM_BASE_URL` / `LLM_ALLOWED_HOSTS`.

Out of scope:

- The quality, tone, or correctness of model output. Review findings are
  suggestions computed from an LLM; they are not a security boundary.
- The absence of linters or SAST. This project ships none by design — see
  "Honest limits" in the README.
- Vulnerabilities in a self-hosted model endpoint or reverse proxy you control.
- Rate limiting, DDoS, or resource exhaustion on an exposed instance that was
  not hardened per the checklist below.

## Hardening checklist

Before exposing an instance, work through
[docs/OPERATIONS.md § Checklist before exposing it](docs/OPERATIONS.md#checklist-before-exposing-it):
set `DASHBOARD_TOKEN` and `WEBHOOK_SECRET` to long random values, keep
`AUTO_APPROVE` and `AUTO_MERGE` off until you trust the output, mount the
private key read-only, keep `DB_PATH` on persistent storage, and terminate TLS
at a reverse proxy that forwards `X-Forwarded-Proto: https`.
