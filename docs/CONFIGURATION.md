# Configuration

Every runtime setting is an environment variable. There is no config file to
parse beyond an optional `.env`; `.ekravo.yml` sets per-repository review
behaviour only.

See also: [Architecture](ARCHITECTURE.md), [HTTP API](API.md),
[Operations](OPERATIONS.md).

## How configuration is loaded

1. `.env` in the working directory is read first, if present. Real process
   environment variables always win over `.env`.
2. Every key is resolved from the environment, falling back to the default
   listed below when unset or malformed.
3. `ekravo-review -check` validates the result and exits without starting the
   bot. A validation failure prints every problem at once and exits non-zero.

Docker Compose injects `.env` via `env_file:` and pins `ADDR=:8090` inside the
container, so the container always listens on 8090 no matter what is in `.env`.

## Deployment modes

The mode is inferred, not configured:

- **Webhook mode** — `WEBHOOK_SECRET` is set. GitHub delivers events to
  `https://YOUR_HOST/webhook`. This is the recommended mode.
- **Polling mode** — `WEBHOOK_SECRET` is empty. The bot polls the repositories
  in `GITHUB_REPO` on `POLL_INTERVAL`. State per comment is kept in
  `POLLER_WATERMARK_FILE`.

The HTTP surface (dashboard, `/healthz`, `/readyz`, `/metrics`) always runs in
both modes.

At minimum you must provide GitHub credentials (a GitHub App or a token) and,
for webhook mode, a `WEBHOOK_SECRET`; you must also provide `GITHUB_REPO` in
polling mode. The built-in Ekravo endpoint additionally requires `LLM_API_KEY`.

## Reference

Defaults are the values resolved when the variable is unset. Boolean values
accept `1/0`, `true/false`, `yes/no`, `on/off`. Durations accept Go syntax
(`300s`, `2m`) or a bare number of seconds.

### GitHub authentication

| Variable | Default | Description |
|---|---|---|
| `GITHUB_TOKEN` | _(empty)_ | Personal access token. Works alone, or instead of the GitHub App fields. |
| `GITHUB_APP_ID` | `0` | GitHub App ID. Needs a private key. |
| `GITHUB_APP_PRIVATE_KEY_PATH` | _(empty)_ | Path to the App's `.pem` private key file. |
| `GITHUB_APP_PRIVATE_KEY` | _(empty)_ | Inline private key alternative (use `\n` for newlines). |
| `GITHUB_APP_INSTALLATION_ID` | `0` | Optional. Installations are resolved automatically per repository. |
| `GITHUB_API_URL` | `https://api.github.com` | GitHub Enterprise API base URL. Must be `https` unless the host is loopback. |

Set either `GITHUB_TOKEN` or both `GITHUB_APP_ID` and a private key
(`GITHUB_APP_PRIVATE_KEY_PATH` or `GITHUB_APP_PRIVATE_KEY`).

`GITHUB_API_URL` carries a bearer credential (the installation token and the
App's signed JWT), so it must use `https`. A non-loopback `http` URL such as
`http://ghe.example/api/v3` fails validation at startup; loopback hosts
(`127.0.0.1`, `::1`, `localhost`) may use `http` for a local proxy or test
server. GitHub Enterprise Server normally serves the API at
`https://ghe.example/api/v3`.

### Repositories

| Variable | Default | Description |
|---|---|---|
| `GITHUB_REPO` | _(empty)_ | Polling mode: comma-separated `owner/repo` list. Required in polling mode. |
| `IGNORE_REPOS` | _(empty)_ | Comma-separated repositories the bot must never review. Matched case-insensitively. |

### Bot behaviour

| Variable | Default | Description |
|---|---|---|
| `BOT_HANDLE` | `ekravo-review` | The App's username, used to parse `@handle` commands. |
| `REPO_URL` | `https://github.com/ekravo/Ekravo-review` | Shown in review footers. |
| `AUTO_APPROVE` | `false` | Submit `APPROVE`/`REQUEST_CHANGES` instead of `COMMENT`. With `false` every review is a `COMMENT`, so an automated consumer must gate on the machine block's `status` (or the `status` field of `/api/reviews`) instead of the GitHub review state. See [AGENT_LOOP.md](AGENT_LOOP.md#verdicts-and-github-review-events). |
| `AUTO_MERGE` | `false` | Merge a PR only when the review approves it and GitHub reports the commit mergeable and clean. |
| `AUTO_MERGE_METHOD` | `merge` | `merge`, `squash`, or `rebase`. |
| `SKIP_DRAFT_PRS` | `true` | Skip draft pull requests. |
| `RECHECK_UPDATED_PRS` | `true` | Review again when a PR receives new commits. |
| `POLL_INTERVAL` | `300s` | How often polling mode scans for work. |
| `POLLER_WATERMARK_FILE` | `poller-watermark.json` next to `DB_PATH` | Persisted comment watermark and processed-command set. Empty disables persistence. |
| `BOT_TRUSTED_LOGINS` | _(empty)_ | Comma-separated logins allowed to run privileged commands even without OWNER/MEMBER/COLLABORATOR status. For service bots and out-of-org maintainers only. |
| `WEBHOOK_SECRET` | _(empty)_ | Set to enable webhook mode. Must be at least 16 characters. Generate with `openssl rand -hex 32`. |
| `ADDR` | `:8090` | HTTP listen address for webhook, dashboard, health, and metrics. This is the only listen-port setting the app reads. |

`ADDR` left empty falls back to `:WEBHOOK_PORT` (default `8090`); a bare
non-loopback address like `:8090` listens on every interface.

### Concurrency and size limits

| Variable | Default | Description |
|---|---|---|
| `WORKERS` | `4` | Parallel review workers. Must be at least 1. |
| `QUEUE_SIZE` | `100` | Bounded worker queue. When full, the webhook returns `503`. Must be at least 1. |
| `IGNORE_FILE_PATTERNS` | lockfiles, minified files, `dist/*`, `build/*`, `.next/*`, `__pycache__/*`, `vendor/*` | Comma-separated globs removed from the diff before review. |
| `MAX_FILES_IN_DIFF` | `100` | Files reviewed per pull request. |
| `MAX_LINES_PER_FILE` | `2000` | Lines reviewed per file. |

### Language model

| Variable | Default | Description |
|---|---|---|
| `LLM_BASE_URL` | `https://ekravo.com/v1` | OpenAI-compatible endpoint. Any provider works. |
| `LLM_API_KEY` | _(empty)_ | Bearer key. Required for the hosted Ekravo endpoint; local servers may omit it. |
| `LLM_MODELS` | `deepseek-api/deepseek-flash,deepseek/deepseek-v4-flash,openrouter/free` | Priority-ordered failover chain, tried left to right. |
| `LLM_ALLOWED_HOSTS` | _(empty)_ | Extra hosts allowed to receive the API key. Comma-separated bare hostnames or `*.suffix` patterns. Loopback and a built-in provider list need no entry. |
| `LLM_TIMEOUT` | `180s` | Per-call timeout. |
| `LLM_MAX_TOKENS` | `4096` | Response token budget. |
| `LLM_TEMPERATURE` | `0.1` | Sampling temperature. |
| `LLM_REASONING_EFFORT` | `none` | `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or `auto`. Leave `none` for JSON reviews. |
| `LLM_CHUNK_CHARS` | `120000` | Diff characters per model call. Must be at least 2000. |
| `MAX_FINDINGS` | `25` | Findings requested per review. |

The API key is a bearer credential, so `LLM_BASE_URL` is validated before any
request: loopback (http or https) and a built-in list of known providers work
out of the box; every other host must use https and be named in
`LLM_ALLOWED_HOSTS`. See [Architecture](ARCHITECTURE.md) for the fallback path.

### Repository context

| Variable | Default | Description |
|---|---|---|
| `CONTEXT_MODE` | `off` | `off`, `shadow`, or `on`. See below. |
| `CONTEXT_FETCH` | `auto` | `auto`, `tarball`, `git`, or `api`. |
| `CONTEXT_CACHE_DIR` | `.ekravo-context` | Where fetched sources and the parse cache live. |
| `CONTEXT_MAX_CHARS` | `10000` | Reference characters per section. At least 1000 when set. |
| `CONTEXT_MAX_TOTAL_CHARS` | `30000` | Reference characters per review. |
| `CONTEXT_MAX_FILES` | `8` | Snippets per section. |
| `CONTEXT_MAX_FILE_KB` | `512` | Skip files larger than this. |
| `CONTEXT_MAX_REPO_MB` | `200` | Tarball download abort size. |
| `CONTEXT_CACHE_ROWS` | `200000` | Parse-cache row ceiling. |
| `CONTEXT_RATIO_MAX` | `0.35` | Reference / diff character ratio. Between 0 and 1. |
| `CONTEXT_MIN_DIFF_CHARS` | `400` | Diffs smaller than this skip retrieval. |
| `CONTEXT_TIMEOUT` | `20s` | Soft budget for a context build. At least 1s. |
| `CONTEXT_PARSE_WORKERS` | `0` | Parse parallelism. `0` means `min(NumCPU, 8)`. |
| `CONTEXT_LANGS` | _(empty)_ | All registered grammars. Comma list to restrict languages. |
| `CONTEXT_LEARNINGS` | `true` | Inject stored learnings into review prompts. |
| `CONTEXT_SIMHASH` | `true` | Use similar-code detection. |

Repository context modes:

- `off` — diff only. This is the default and the safe rollout position.
- `shadow` — fetch, index, and log context without sending it to the model.
  Use it to measure coverage on real repositories before a prompt changes.
- `on` — send validated reference snippets with each section.

Context retrieval is bounded and fail-open: it uses a 20 s soft budget, a
partial index is acceptable, and a failed build sends an empty block rather than
failing the review.

> **Disk usage is not capped.** `CONTEXT_MAX_REPO_MB` limits a single tarball
> download and `CONTEXT_CACHE_ROWS` bounds the parse-cache rows, but the fetched
> sources under `CONTEXT_CACHE_DIR` are kept by immutable SHA with no TTL and no
> total-size limit. Monitor disk and prune the cache directory yourself.

### Web evidence

| Variable | Default | Description |
|---|---|---|
| `WEB_RESEARCH` | `true` | Verify externally checkable claims (versions, CVEs, API existence) before posting critical/high findings. |
| `WEB_RESEARCH_MAX_QUERIES` | `3` | Queries per review. Between 1 and 10 while enabled. |
| `WEB_RESEARCH_TIMEOUT` | `15s` | Per-request timeout. |
| `WEB_RESEARCH_RESULTS` | `4` | Results considered per query. |

Local logic findings are never sent for verification. Requires web search to be
enabled on the API key.

### Dashboard

| Variable | Default | Description |
|---|---|---|
| `DASHBOARD_ENABLED` | `true` | Serve the embedded dashboard at `/`. |
| `DASHBOARD_TOKEN` | _(empty)_ | Login token for the dashboard and bearer token for `/metrics`. |

The dashboard fails closed on the **listen** address. With `DASHBOARD_TOKEN`
empty and `ADDR` not loopback (`:8090`, `0.0.0.0:8090`, `[::]:8090`), startup
logs an error and the dashboard is disabled, so every dashboard route returns
`404`. An empty token is accepted only with a loopback bind such as
`ADDR=127.0.0.1:8090`. Generate a token with `openssl rand -hex 32`.

Because a reverse proxy or tunnel can reach a loopback port, an empty token is
not an authentication boundary once anything else can reach the port. Set
`DASHBOARD_TOKEN` whenever the dashboard can be proxied.

### Rate limiting

| Variable | Default | Description |
|---|---|---|
| `RATE_LIMIT_ENABLED` | `true` | Token-bucket limiter for dashboard writes, webhook deliveries, and bot commands. |
| `RATE_LIMIT_PER_MINUTE` | `60` | Sustained requests per minute for one caller (dashboard or webhook client address, or GitHub login for commands). |
| `RATE_LIMIT_BURST` | `20` | Back-to-back requests one caller may make. |

Dashboard writes and signed webhook deliveries are keyed by the connection's
remote address; bot commands are keyed by the commenter's GitHub login.
Over-budget dashboard writes and webhook deliveries answer `429` with
`Retry-After` (the refused delivery stays eligible for GitHub's retry);
over-budget commands are dropped and logged. `/metrics`, `/api/health`,
`/healthz` and `/readyz` are never limited. Set `RATE_LIMIT_ENABLED=false` only
when a trusted proxy already does this.

### Storage and logging

| Variable | Default | Description |
|---|---|---|
| `DB_PATH` | `ekravo-review.db` | SQLite database file. One process per file. |
| `STATE_FILE` | `.processed_prs.json` | Legacy state file imported by `-migrate`. |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARN`, or `ERROR`. |
| `LOG_FORMAT` | `text` | `text` or `json`. |

## Deprecated keys

| Variable | Status | Notes |
|---|---|---|
| `WEBHOOK_PORT` | Deprecated | Only used as a fallback for the port in `ADDR` when `ADDR` is unset. It controls no published port. Set `ADDR` instead. |

## `.ekravo.yml`

Per-repository review shaping is read from `.ekravo.yml` at the repository root
(the base commit of the pull request). Absent fields fall back to the defaults
below. Context budgets, fetch strategy, and languages are environment settings
(`CONTEXT_*`), not per-repo keys; learnings live in the database and are managed
with `@bot learn|forget`.

```yaml
tone: technical            # technical | strict | balanced | lenient (default: technical)
style: detailed            # detailed | concise (default: detailed)
focus: [bugs, security]    # bugs, security, performance, code-quality,
                           # test-coverage, docs (empty = all)
ignore_patterns: ["vendor/**", "**/*.gen.go"]
custom_instructions: "Prefer early returns over deep nesting"
max_findings: 25           # 1-100 (values <= 0 become 25, > 100 become 100)
block_on: high             # critical | high | medium | none (default: high)
```

Field reference:

| Key | Type | Default | Notes |
|---|---|---|---|
| `tone` | string | `technical` | Also `strict`, `balanced`, `lenient`. Unknown values become `technical`. |
| `style` | string | `detailed` | Anything other than `concise` becomes `detailed`. |
| `focus` | string list | all six areas | Unknown entries are dropped; an empty list means every focus area. |
| `ignore_patterns` | string list | empty | Extra globs removed per repository. |
| `custom_instructions` | string | empty | Appended to the review prompt. |
| `max_findings` | int | `25` | Clamped to 1-100. |
| `block_on` | string | `high` | `critical`, `high`, `medium`, `none`. **Any unrecognised value falls back to `high`.** |

`block_on` sets the severity that blocks a merge: `critical` blocks only
critical findings, `high` blocks critical and high, `medium` blocks medium and
above, and `none` blocks nothing (advisory only). Note that `off` and `low` are
**not** valid values — writing them silently yields `high`, the strictest useful
setting, not the lenient one you may have intended. Use `none` to disable
blocking.

## Validation

`ekravo-review -check` loads the configuration, runs validation, and exits.
Validation rejects:

- No usable GitHub credentials: neither `GITHUB_TOKEN` nor (`GITHUB_APP_ID` plus
  a private key).
- No work source: `GITHUB_REPO` empty in polling mode (`WEBHOOK_SECRET` unset).
- `LLM_API_KEY` empty while `LLM_BASE_URL` is the hosted Ekravo endpoint.
- Empty `LLM_MODELS`.
- An unusable `LLM_BASE_URL` (scheme, missing host, or a host not approved and
  not in `LLM_ALLOWED_HOSTS`), or a malformed `LLM_ALLOWED_HOSTS` entry.
- `GITHUB_API_URL` with a non-`https` scheme on a non-loopback host, or a value
  that is not an absolute URL.
- `WORKERS < 1`, `QUEUE_SIZE < 1`.
- `AUTO_MERGE_METHOD` not one of `merge`, `squash`, `rebase`.
- `LLM_CHUNK_CHARS < 2000`.
- `CONTEXT_MODE` not `off`/`shadow`/`on`, or `CONTEXT_FETCH` not
  `auto`/`tarball`/`git`/`api`.
- `CONTEXT_MAX_CHARS` nonzero and below 1000; `CONTEXT_RATIO_MAX` outside 0-1;
  `CONTEXT_TIMEOUT` nonzero and below 1s.
- `WEB_RESEARCH_MAX_QUERIES` outside 1-10 while web research is enabled.
- `WEBHOOK_SECRET` set but shorter than 16 characters.

Run `ekravo-review -version` to print the build version, commit, and date.
