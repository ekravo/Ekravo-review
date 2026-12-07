# Architecture

Ekravo Review is one Go binary that reads a pull request diff, optionally adds
repository context, asks an LLM for findings per section, computes a verdict in
code, and posts a review with a hidden machine-readable block.

See also: [Configuration](CONFIGURATION.md), [HTTP API](API.md),
[Operations](OPERATIONS.md), and the historical
[repo-context design record](design/repo-context.md).

## Process model

- **One binary.** No external services, no message broker, no sidecar.
- **One SQLite file.** `DB_PATH` holds review history, learnings, the watch list,
  and the parse cache. It is a single-writer design: run exactly one process per
  database, do not scale horizontally.
- **One HTTP listener.** `ADDR` serves webhooks, the dashboard, health, and
  metrics in both webhook and polling mode. Polling mode differs only in where
  work comes from; the HTTP surface still runs so the dashboard and health
  checks are available.
- **A bounded worker pool.** `WORKERS` goroutines consume a queue of `QUEUE_SIZE`.

## Request flow

Webhook mode:

```
GitHub ──POST /webhook──► verify HMAC (X-Hub-Signature-256)
                            │
                            ├─ dedupe by X-GitHub-Delivery (1h TTL, 4096 cap)
                            │
                            └─ dispatch(event)
                                 ├─ pull_request  opened|synchronize|ready_for_review|reopened
                                 │     └─ OnPullRequest → watch check → enqueuePR
                                 ├─ pull_request  closed → record merged/closed state
                                 └─ issue_comment created → parse @handle command → OnCommand
                                       │
                                       ▼
                          queue.SubmitOrJoin(key = "repo#number")
                                       │
                                       ▼
                          app.ReviewPR
                            ├─ diffFor / parseFiles
                            ├─ plan sections
                            ├─ sectionContext   (CONTEXT_MODE)
                            ├─ one LLM call per section (LLM_MODELS fallback chain)
                            ├─ validate + dedupe findings
                            ├─ Decide(findings, block_on)   ← verdict computed here
                            └─ post review body + machine block (+ optional auto-merge)
```

Polling mode replaces the webhook entry point with a poller that scans the
watched repositories on `POLL_INTERVAL`, tracks a comment watermark in
`POLLER_WATERMARK_FILE`, and feeds the same `enqueuePR` and `handleCommand`
paths. No transport can enqueue a privileged command without passing the shared
authorization check in `handleCommand`.

## Packages

| Package | Responsibility |
|---|---|
| `cmd/ekravo-review` | Flag parsing (`-version`, `-check`, `-migrate`), logger setup, process lifecycle. |
| `internal/app` | Orchestration: worker wiring, `ReviewPR`, command handling, authorization, auto-merge, PR-state reconciliation. |
| `internal/config` | Environment loading, validation, endpoint allowlist, `.ekravo.yml` parsing. |
| `internal/poller` | Polling-mode comment and PR discovery plus the watermark. |
| `internal/server` | HTTP surface: webhook verification, health, metrics, dashboard API, sessions, delivery dedupe. |
| `internal/queue` | Bounded worker pool that coalesces jobs per key. |
| `internal/review` | Findings, verdict decision, prompt assembly, rendering, and the machine block. |
| `internal/repocontext` | Repository context: fetch, parse/index, retrieve, render, similarity, parse cache. |
| `internal/store` | SQLite persistence: reviews, settings/watch, learnings, severity rollup. |
| `internal/githubx` | GitHub API client: PRs, diffs, files, reviews, permissions, repo listing. |
| `internal/llm` | OpenAI-compatible client with a model fallback chain. |
| `internal/research` | Web-evidence verification client. |
| `internal/diff` | Diff parsing into files, hunks, and chunks. |
| `internal/webui` | Embedded dashboard assets and handler. |
| `internal/version` | Build version, commit, and date: stamped by `-ldflags`, with the module version as a fallback for `go install module@version`. |

## Verdict logic

The verdict is a pure function of validated findings; the model never decides it.
`review.Decide` maps `block_on` to a severity threshold:

| `block_on` | Blocks at |
|---|---|
| `critical` | critical |
| `high` (default) | critical and high |
| `medium` | critical, high, medium |
| `none` | nothing |

`Decide` returns `changes` when any finding meets the threshold, `suggestions`
when there are findings but none block, and `approve` when there are none. An
unknown `block_on` falls back to `high`. The posted machine block maps the
decision plus coverage into the status enum (`action_required`, `pass`,
`pass_with_suggestions`, `incomplete`, `error`); a truncated or partially failed
review is never `pass`. See [AGENT_LOOP.md](AGENT_LOOP.md) for the contract.

## Repository context

`CONTEXT_MODE` controls retrieval from the base commit:

- `off` — diff only (default).
- `shadow` — fetch, index, and log, but do not send context.
- `on` — send validated reference snippets with each section.

A context build runs under a 20 s soft budget (`CONTEXT_TIMEOUT`); a partial
index is acceptable, and any failure sends an empty block rather than failing
the review. Retrieval is name-based and bounded by `CONTEXT_MAX_CHARS`,
`CONTEXT_MAX_TOTAL_CHARS`, `CONTEXT_MAX_FILES`, and `CONTEXT_RATIO_MAX`. It
reduces missed callers; it does not prove absence. Fetched sources are cached by
immutable SHA with no TTL and no total-size cap — see
[Configuration](CONFIGURATION.md#repository-context).

## Storage

The single SQLite database (WAL mode) holds:

| Table | Purpose |
|---|---|
| `reviews` | One row per reviewed head SHA, with verdict, findings count, token/context usage, and PR state. Unique on `(repo, pr, head_sha)`. |
| `settings` | Key/value rows, including the watch list (`watch`). |
| `learnings` | Repository-scoped rules injected into prompts, with a hit counter. |
| `parse_cache` | Content-hash parse results for repository context, bounded by `CONTEXT_CACHE_ROWS`. |

Schema migrations run at startup and are additive, so upgrades keep history and
downgrades keep the new columns.

## Failure modes

- **Queue full** — the webhook returns `503` with `Retry-After: 30` so GitHub
  redelivers instead of losing the review.
- **All sections failed** — the bot posts a short failure comment with an `error`
  machine block rather than staying silent.
- **Rate limits** — GitHub `429`/`5xx` and LLM calls are retried with backoff;
  LLM calls fall back through `LLM_MODELS`.
- **Context failure** — fail-open: the review proceeds with no reference block.
- **Duplicate deliveries** — deduplicated by `X-GitHub-Delivery` (TTL-bounded).
  Separately, the queue coalesces jobs per `repo#pr`, so one PR is never reviewed
  twice concurrently.
- **Bot-authored comments** — ignored for `@handle` commands to prevent loops.
