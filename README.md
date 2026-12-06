# Ekravo Review

[![CI](https://github.com/ekravo/Ekravo-review/actions/workflows/ci.yml/badge.svg)](https://github.com/ekravo/Ekravo-review/actions/workflows/ci.yml)

Self-hosted AI reviewer for GitHub pull requests. One Go binary, one SQLite
file, MIT. Powered by [Ekravo](https://ekravo.com) by default.

It reads the diff, optionally pulls surrounding code from the base commit
(`CONTEXT_MODE=on`; off by default), and posts findings on the exact lines that
changed. The verdict is computed in code from the validated findings, so the
model cannot announce an approval on its own.

Built for the agent loop: most PRs are opened by AI coding agents that read the
review, fix, push, and repeat until green. Every review carries a hidden
machine-readable block with a stable status enum and finding IDs — see
[docs/AGENT_LOOP.md](docs/AGENT_LOOP.md) for the contract.

## Run

You need Go 1.26.11+, a GitHub App (or a personal token) and an
[Ekravo](https://ekravo.com) API key.

    cp .env.example .env
    # set GITHUB_APP_ID, GITHUB_APP_PRIVATE_KEY_PATH, LLM_API_KEY
    go run ./cmd/ekravo-review -check
    go run ./cmd/ekravo-review -version
    go run ./cmd/ekravo-review

Dashboard: http://localhost:8090 — set `DASHBOARD_TOKEN` first
(`openssl rand -hex 32`). With the default `ADDR=:8090` the dashboard is disabled
and returns 404 until a token is set; alternatively bind `ADDR=127.0.0.1:8090`
for local-only use without a login.

First time? [Create and install the GitHub App](docs/GITHUB_APP.md) — it lists
the exact permissions and webhook events. TLS, backups, upgrades, metrics auth
and the data flow are covered in [docs/OPERATIONS.md](docs/OPERATIONS.md).

The Repositories page lists every repository your GitHub App installations can
reach, reviewed or not. Only watched repositories get reviewed: leave *Watch all
repositories* on, or switch it off and pick repositories one by one. The search
box and the All / Watched / Paused / No reviews filters only narrow the view.

The Reviews page keeps live work in **Now** (blocking findings) and **Next**
(approved or advisory), and moves merged or closed pull requests to **Done**.
Sort by newest or by repository; repository order is applied server-side and
groups cards under each repo, so it holds across pages.

## Commands

Comment on a pull request with your bot handle:

    @yourbot review         full review
    @yourbot recheck        review the latest head again (same path as review)
    @yourbot explain        what this PR does, in plain language
    @yourbot summarize      five bullets
    @yourbot learn <rule>   remember a repo-scoped rule
    @yourbot learnings      list rules
    @yourbot forget <id>    remove one

`review` and `recheck` run the same review path; `recheck` forces a fresh run of
the current head. Commands are authorized: the sender must be a collaborator,
member, or owner, or listed in `BOT_TRUSTED_LOGINS`. Bot-authored comments are
ignored.

## The model

Ekravo is the AI this reviewer is built for and the one we recommend. The
default endpoint and model chain point at [ekravo.com](https://ekravo.com), so a
single key is all it takes:

    LLM_BASE_URL=https://ekravo.com/v1
    LLM_API_KEY=ek_...                # create one at https://ekravo.com
    LLM_MODELS=deepseek-api/deepseek-flash,deepseek/deepseek-v4-flash,openrouter/free

The chain is tried in order, so the cheap fast model handles most reviews and
the stronger ones take over when a response comes back empty, malformed or is
rate-limited. Reasoning is off by default: JSON reviews truncate when reasoning
tokens eat the budget.

Any OpenAI-compatible endpoint still works if you self-host — LM Studio, Ollama,
llama.cpp, vLLM — by overriding `LLM_BASE_URL` and `LLM_MODELS`. Nothing else in
the app assumes Ekravo, but every default is tuned for it.

## Settings worth knowing

    LLM_BASE_URL, LLM_API_KEY, LLM_MODELS   Ekravo endpoint and failover chain
    LLM_ALLOWED_HOSTS=                      extra https hosts allowed to receive
                                            the key (loopback and known providers
                                            are allowed by default)
    CONTEXT_MODE=off|shadow|on               repository context
    AUTO_APPROVE=false                       post COMMENT instead of APPROVE
    AUTO_MERGE=false                         merge clean approvals
    WEB_RESEARCH=true                        verify version and CVE claims
    DASHBOARD_TOKEN=                         set a value to require a login

The full reference — every environment variable, deployment mode, and the
`.ekravo.yml` schema — is in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).
Per-repo overrides go in a `.ekravo.yml` file at the repository root.

## Architecture

```
GitHub / poller ──► server (verify, dedupe) ──► queue (coalesce per PR)
                                                     │
                                                     ▼
                                             app.ReviewPR
                                    diff ─► context ─► LLM per section
                                                     │
                                   validate ─► Decide (verdict in code)
                                                     │
                                     review + machine block ─► GitHub
                                                     └────► store (SQLite)
```

| Package | Responsibility |
|---|---|
| `cmd/ekravo-review` | Flags, logging, process lifecycle. |
| `internal/app` | Orchestration, authorization, auto-merge. |
| `internal/server` | Webhook, health, metrics, dashboard API. |
| `internal/poller` | Polling-mode discovery and watermark. |
| `internal/queue` | Bounded worker pool with per-key coalescing. |
| `internal/review` | Findings, verdict, prompts, rendering, machine block. |
| `internal/repocontext` | Fetch, parse, index, retrieve reference code. |
| `internal/store` | SQLite persistence. |
| `internal/githubx` | GitHub API client. |
| `internal/llm` | OpenAI-compatible client with model fallback. |
| `internal/research` | Web-evidence verification. |
| `internal/diff` | Diff parsing. |
| `internal/webui` | Embedded dashboard. |
| `internal/config` | Environment and `.ekravo.yml` config. |

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the request flow, verdict
logic, storage tables, and failure modes.

## Docker

    cp .env.example .env
    docker compose up -d --build

The container runs as an unprivileged user (UID/GID 10001) and stores state in
the `ekravo-data` named volume, so no host `chown` is needed. Set `HOST_PORT`
to change the published port (default `8090`); the container always listens on
`8090`. Because `ADDR` is pinned to `:8090` inside the container, binding
loopback is not an option there — you must set `DASHBOARD_TOKEN` or the
dashboard returns 404. To keep the database on the host instead, swap the volume
for `./data:/data` and run `sudo chown -R 10001:10001 ./data` first.

## Development

    make build      # bin/ekravo-review with version stamped from git
    make test       # go test -race ./...
    make lint       # go vet + gofmt check
    make vuln       # govulncheck (same version as CI)
    make check      # validate configuration and exit

`go test -race ./...` and a clean `gofmt` are the bar for a pull request. See
[CONTRIBUTING.md](CONTRIBUTING.md) for setup, style, and review expectations.

## Honest limits

No linters or SAST. GitHub only. One process per database. Context retrieval is
name-based and bounded: it reduces missed callers, it does not prove absence.
Web evidence can be wrong. Auto-merge does not wait for pending checks.

## Data and privacy

A review sends the pull request diff, selected surrounding code, and repository
metadata to the LLM endpoint configured by `LLM_BASE_URL` (Ekravo by default).
When `WEB_RESEARCH=true`, externally checkable claims (versions, CVEs, API
existence) may be sent to the same provider's web search. Local logic findings
are never sent for verification. Review history, learnings, and settings live in
one SQLite file under `DB_PATH`. Set `DASHBOARD_TOKEN` before exposing the
dashboard, and see [docs/OPERATIONS.md](docs/OPERATIONS.md) for the backup and
exposure checklist.

## Documentation

| Document | What it covers |
|---|---|
| [AGENT_LOOP.md](docs/AGENT_LOOP.md) | The hidden machine block and status enum agents gate on. |
| [ARCHITECTURE.md](docs/ARCHITECTURE.md) | Process model, request flow, packages, verdict, storage, failure modes. |
| [API.md](docs/API.md) | Every HTTP route, auth, response shapes, and errors. |
| [CONFIGURATION.md](docs/CONFIGURATION.md) | Every environment variable, deployment modes, and `.ekravo.yml`. |
| [GITHUB_APP.md](docs/GITHUB_APP.md) | Creating and installing the GitHub App: permissions and events. |
| [OPERATIONS.md](docs/OPERATIONS.md) | TLS, exposure checklist, backups, upgrades, health, troubleshooting. |
| [design/repo-context.md](docs/design/repo-context.md) | Historical design record for repository context. |

## Third-party licenses

Ekravo Review is MIT (see [LICENSE](LICENSE)). Direct dependencies are
permissive and compatible:

- [gotreesitter](https://github.com/odvcencio/gotreesitter) — MIT. Bundles the
  upstream tree-sitter grammars and query files under their own permissive
  licenses; no separate `NOTICE` is shipped.
- [modernc.org/sqlite](https://gitlab.com/cznic/sqlite) — BSD-3-Clause, a cgo-free
  transpilation of SQLite (SQLite itself is public domain).
- [gopkg.in/yaml.v3](https://gopkg.in/yaml.v3) — MIT and Apache-2.0.

## License

MIT.
