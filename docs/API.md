# HTTP API

The binary serves one HTTP surface for webhooks, health checks, metrics, and the
dashboard. All routes are registered on the same listener (`ADDR`).

See also: [Configuration](CONFIGURATION.md), [Architecture](ARCHITECTURE.md),
[Operations](OPERATIONS.md).

## Authentication

Two mechanisms, both compared in constant time:

- **Bearer token** — `Authorization: Bearer <DASHBOARD_TOKEN>`. Used by scripts
  and Prometheus scrapers. Accepted on every protected route.
- **Session cookie** — obtain it from `POST /api/session` with `{"token": ...}`;
  the browser then sends an opaque `ekravo_dash` HttpOnly cookie. The token is
  never stored in the cookie. Sessions live in memory: a restart or `DELETE`
  revokes them, and each session expires after 7 days.

Protected routes return `401` with `{"error":"unauthorized"}` when neither
credential is valid. Routes are also `404` when the dashboard is disabled
(`DASHBOARD_ENABLED=false`, or no token on a non-loopback bind).

Behind the cookie check sits a second CSRF layer: a state-changing dashboard
request (`POST`, `PUT`, `PATCH`, `DELETE`) whose `Origin` — or `Referer` when
`Origin` is absent — names a host other than the request's own `Host` is refused
with `403 {"error":"cross-origin request refused"}`. An unparseable value or
`null` (sandboxed iframe, `file://`) also fails closed. Requests that carry
neither header, such as `curl` and scripts, pass, because a browser CSRF attack
cannot omit them.

## Public routes

These need no login.

### `POST /webhook`

GitHub's event target. Requires `X-Hub-Signature-256` (HMAC-SHA256 of the body
with `WEBHOOK_SECRET`) and reads `X-GitHub-Delivery` for deduplication and
`X-GitHub-Event` for dispatch.

| Status | Meaning |
|---|---|
| `202 Accepted` | Delivery accepted into the queue. |
| `200 OK` | `ping` event (`pong`) or a duplicate delivery already handled. |
| `400 Bad Request` | Unreadable body or an unparseable payload. |
| `401 Unauthorized` | Missing or invalid signature (also when `WEBHOOK_SECRET` is unset). |
| `405 Method Not Allowed` | Not a POST. |
| `413 Request Entity Too Large` | Body over 5 MiB. |
| `429 Too Many Requests` | The per-client webhook bucket is empty: `{"error":"rate limited"}` with a positive `Retry-After` in seconds. The delivery is not remembered, so GitHub's retry is accepted once the bucket refills. |
| `503 Service Unavailable` | Worker queue full. Sends `Retry-After: 30` so GitHub redelivers. |

### `GET /healthz`

Liveness only. Always `200` with `ok`.

### `GET /readyz`

Readiness. Runs a 2-second database ping. Returns `200` with `ok`, or `503` with
`dependency unavailable` when SQLite is unreachable.

### `GET /metrics`

Prometheus text exposition (`ekravo_review_*` series). Part of the admin
surface: it returns `404` when the dashboard is disabled (no token on a
non-loopback bind, or `DASHBOARD_ENABLED=false`). When `DASHBOARD_TOKEN` is set
it requires the bearer token and otherwise returns `401` with
`WWW-Authenticate: Bearer realm="metrics"`. When the token is empty the counters
are unauthenticated, but only a loopback bind reaches them.

Exported series:

- `ekravo_review_review_duration_seconds` — histogram of one review attempt,
  with buckets at 1, 5, 15, 30, 60, 120, 300, and 600 seconds.
- `ekravo_review_findings_total{severity,category}` — counter of reported
  findings. Label values come from model output and are escaped.
- `ekravo_review_queue_depth` — gauge of reviews queued or currently running.
- Counters: reviews, findings, auto-merges, failures, LLM calls, rate-limited
  requests, and dashboard-triggered reviews.

### `GET|HEAD /api/health`

Public health JSON. Returns `503` when the database ping fails.

```json
{ "ok": true, "db": true, "version": "0.2.0" }
```

Any method other than GET/HEAD returns `405`.

### `POST|DELETE /api/session`

Login and logout. `404` when the dashboard is disabled.

`POST` body `{"token":"<DASHBOARD_TOKEN>"}` sets the session cookie and returns
`200 {"ok":true}`. Bad JSON is `400`; a wrong token is `401 {"error":"invalid token"}`;
a full session table is `503 {"error":"session unavailable"}`.

Failed logins are throttled: more than 10 failed `POST` attempts from one client
IP inside a minute returns `429 {"error":"too many attempts"}` with
`Retry-After: 60`. The counter is keyed on the connection's remote address only —
`X-Forwarded-For` and similar headers are ignored, so a reverse proxy in front of
the dashboard collapses every client onto one key. A successful login resets it.

`DELETE` revokes the current session and clears the cookie, returning
`200 {"ok":true}`. Other methods return `405` with `Allow: POST, DELETE`.

## Dashboard routes

All of these require a valid credential and return `404` when the dashboard is
disabled. They also set `Cache-Control: no-store`.

### `GET /api/overview`

Daily activity summary. Optional `?days=1..90` (default `14`).

```json
{
  "totals":  { "reviews": 0, "approve": 0, "changes": 0, "suggestions": 0,
               "findings": 0, "repos": 0, "merged": 0, "files": 0 },
  "series":  [ { "date": "2026-01-02", "reviews": 3, "findings": 5 } ],
  "recent":  [ /* review objects, see below */ ],
  "runtime": { /* runtime object, see /api/runtime */ }
}
```

### `GET /api/reviews`

Paginated review list. Query parameters:

- `limit` — 1-100 (default 25).
- `offset` — rows to skip (default 0).
- `q` — search text, truncated to 200 characters.
- `sort` — `newest` (default) or `repo`.
- `verdict` — filter by verdict.
- `repo` + `pr` — look one pull request up by its natural key instead of paging
  the list. Both are required together; `repo` must be an exact `owner/name` and
  `pr` a positive number, otherwise the response is `400`. An unknown pull
  request is `404`. The response is the same shape as `GET /api/reviews/{id}`,
  so a caller that never saw the numeric review id can still gate on `status`.

```json
{
  "reviews": [ { "id": 1, "repo": "owner/repo", "pr": 42, "title": "...",
                 "verdict": "approve", "severity": "high", "status": "pass",
                 "coverage": { "complete": true, "truncated": false },
                 "state": "merged", "findings": 2,
                 "created_at": "2026-01-02T03:04:05Z" } ],
  "total": 1,
  "counts": { "approve": 1 },
  "state_counts": { "merged": 1 },
  "limit": 25,
  "offset": 0
}
```

Each list item is a review object plus `severity` (the worst finding severity,
precomputed on write), `status`, and `coverage`. `status` and `coverage` are
taken from the machine block stored with the review, so the list agrees with
what the bot posted on the pull request; a row written before the block was
persisted derives `status` from its verdict and reports `incomplete` for an
unknown verdict.

### `GET /api/reviews/{id}`

One review and its findings. `400` for a non-positive id, `404` when not found.

```json
{
  "review":   { /* review object */ },
  "findings": [ /* finding objects */ ],
  "finding_counts": { "open": 2, "resolved": 1, "waived": 0 },
  "status":   "action_required",
  "coverage": { /* machine coverage object */ },
  "machine":  { /* the machine block, see AGENT_LOOP.md */ }
}
```

`findings` is the prose blob stored with the review. `finding_counts` is the
durable lifecycle totals for the findings this review first saw, last saw, or
resolved. `machine` is the exact JSON object the bot embedded in the posted
review body (schema, status, verdict, counts, coverage, and findings with their
stable `id` and `blocking` flag). `status` and `coverage` are the same values
lifted to the top level for a caller that only needs the gate. See
[AGENT_LOOP.md](AGENT_LOOP.md) for the status values.

### `GET /api/reviews/{id}/findings`

The durable per-finding lifecycle for one review. Unlike the prose blob above,
this is one row per fingerprint across review rounds, so a finding that moved
to a shifted line keeps one row. Query parameter `status` filters to `open`,
`resolved`, or `waived`; an unknown value is `400`. An unknown review is `404`.

```json
{
  "review_id": 12,
  "findings": [
    { "id": 3, "fingerprint": "fp-…", "repo": "owner/repo", "pr": 42,
      "path": "app/main.go", "line": 12, "severity": "high",
      "category": "bug", "title": "Nil dereference", "body": "…",
      "status": "open", "review_id": 12,
      "first_seen_review_id": 9, "last_seen_review_id": 12,
      "resolved_review_id": 0, "rounds": 2,
      "created_at": "2026-01-02T03:04:05Z", "updated_at": "2026-01-02T04:05:06Z" }
  ],
  "counts": { "open": 1, "resolved": 0, "waived": 0 }
}
```

`counts` always describes the whole review, even when `status` filters the list.
`resolved_review_id` is the review that stopped reporting the finding.

### `GET /api/reviews/{id}/sarif`

Exports the review's findings as a [SARIF 2.1.0](https://docs.oasis-open.org/sarif/sarif/v2.1.0/sarif-v2.1.0.html)
log, so the findings the review already produced can be uploaded to GitHub code
scanning, an IDE, or any other SARIF consumer without a second review pass. The
response is `200` with `Content-Type: application/sarif+json` and an attachment
filename; an unknown review is `404` and an unknown `status` is `400`.

The document has one `run`. `tool.driver` is named `ekravo-review` and carries
the binary's version, `tool.driver.rules` has one rule per distinct
category/severity (`ekravo/bug`, `ekravo/security`, …), and `results` has one
entry per finding with `ruleId`, `ruleIndex`, `level` (`error` for critical and
high, `warning` for medium, `note` for low), `message.text`,
`locations[].physicalLocation.artifactLocation.uri` set to the repository-relative
path, `region.startLine` when the finding is line-anchored, and a
`partialFingerprints.ekravoFingerprint/v1` entry matching the lifecycle
fingerprint. A waived result carries an `external`/`accepted` suppression rather
than being silently dropped.

By default only `open` findings are exported: re-uploading a resolved or waived
finding would reopen a closed alert on every run. Query parameter `status`
accepts `open` (the default), `resolved`, `waived`, or `all`.

```json
{
  "$schema": "https://json.schemastore.org/sarif-2.1.0.json",
  "version": "2.1.0",
  "runs": [
    { "tool": { "driver": { "name": "ekravo-review", "version": "0.1.0-dev",
                             "rules": [ { "id": "ekravo/security", "name": "security",
                                          "defaultConfiguration": { "level": "error" } } ] } },
      "results": [
        { "ruleId": "ekravo/security", "ruleIndex": 0, "level": "error",
          "message": { "text": "SQL injection" },
          "locations": [ { "physicalLocation": {
            "artifactLocation": { "uri": "app/main.go" },
            "region": { "startLine": 12 } } } ] }
      ] }
  ]
}
```

A review written before the lifecycle tables existed has no lifecycle rows; the
export falls back to the findings blob stored with that review, so an older
review still produces a usable log.

### `GET /api/reviews/{id}/events`

The review-scoped audit trail, newest first. `limit` is 1-500 (default 100).
Event types are `finding_created`, `finding_updated`, `finding_resolved`,
`finding_waived`, and `finding_reopened`. An unknown review is `404`.

```json
{
  "review_id": 12,
  "events": [
    { "id": 41, "review_id": 12, "type": "finding_created",
      "payload": { "fingerprint": "fp-…", "path": "app/main.go",
                   "line": 12, "status": "open" },
      "created_at": "2026-01-02T03:04:05Z" }
  ]
}
```

### `POST /api/waivers`

Accepts one finding fingerprint so it no longer blocks the verdict or an
auto-merge. A matching finding is stored as `waived`; a waiver that exists
before the next review also applies to the finding that review reports.

```json
{ "fingerprint": "fp-…", "reason": "accepted risk",
  "created_by": "maint", "expires_at": "2026-06-01T00:00:00Z" }
```

`fingerprint` is required. `expires_at` is optional RFC3339; an expired waiver
is ignored, so the finding blocks again without a new review. `created_by`
defaults to `unknown`. Answers `201 {"waiver": { … }}`, or `400` for a missing
fingerprint or malformed expiry.

### `DELETE /api/waivers/{fingerprint}`

Removes a waiver and reopens every finding it was the only acceptance for.
Answers `200 {"ok":true}`, or `404` when the fingerprint is not waived.

### `GET /api/repos`

Repository statistics, the watch list, and every repository the App can reach.

```json
{
  "repos": [ { "repo": "owner/repo", "reviews": 12, "findings": 30,
               "last_verdict": "approve", "last_review_at": "2026-01-02T03:04:05Z" } ],
  "watch": { "all": true, "repos": [] },
  "available": ["owner/repo", "owner/other"]
}
```

### `POST /api/reviews/{id}/trigger`

Re-runs the review behind an existing dashboard row. It looks the repository and
pull request up from the stored review, enqueues a forced review, and answers
`202 {"queued":true,"repo":"o/r","pr":3}`. `404` for an unknown review, `400`
for a malformed id, `405` for any method other than POST, `503` with
`Retry-After` when the worker queue is full.

### `POST /api/reviews`

Manual trigger: review one pull request on demand, for a caller that has no
stored review row yet. Body:

```json
{ "repo": "owner/name", "pr": 3, "head_sha": "abc1234" }
```

`head_sha` is optional (`number` is accepted as an alias for `pr`). The
repository must be an exact `owner/name` and the number must be positive;
anything else is `400 {"error":"repo and pr are required"}`. A `head_sha` that is
not 7-64 hexadecimal characters is `400 {"error":"invalid head_sha"}`. The
review is queued on the same worker pool as a webhook delivery, so it cannot run
concurrently with another review of the same pull request.

```json
{
  "queued": true,
  "review_id": 4,
  "repo": "owner/name",
  "pr": 3,
  "head_sha": "abc1234"
}
```

`review_id` identifies the queued request, not a stored review row: the row is
written when the review completes and is reachable through
`GET /api/reviews?repo=owner/name&pr=3`.

| Status | Meaning |
|---|---|
| `202 Accepted` | Queued. |
| `400 Bad Request` | Invalid body, repository, number, or `head_sha`. |
| `401 Unauthorized` | Missing or invalid dashboard credential. |
| `403 Forbidden` | Cross-origin state-changing request. |
| `404 Not Found` | The dashboard is disabled. |
| `405 Method Not Allowed` | Any method other than POST. |
| `409 Conflict` | A review of that head SHA is already queued or running: `{"error":"review already queued for this head"}`. |
| `429 Too Many Requests` | The write rate limit is exhausted (see below). |
| `503 Service Unavailable` | The worker queue is full (`Retry-After: 30`), or the trigger is not wired. |

### `POST /api/review`

Legacy alias for `POST /api/reviews` with the same body and responses. It is
kept so existing scripts keep working.

Both trigger routes require the normal dashboard credential, are subject to the
CSRF origin check, and count against the write rate limit below.

### Rate limiting on writes

Every state-changing dashboard request (`POST`, `PUT`, `PATCH`, `DELETE`) spends
one token from a per-client-address token bucket after authentication. An empty
bucket answers `429 {"error":"rate limited"}` with a positive `Retry-After` in
seconds. Signed webhook deliveries spend from a separate per-client-address
bucket and are refused the same way. Reads, `/metrics`, `/api/health`,
`/healthz` and `/readyz` are never rate-limited, so monitoring and diagnosis
keep working during an abuse burst. Bot commands are limited the same way,
keyed by the commenter's GitHub login; a command over budget is dropped (the
delivery still answers `202` so GitHub does not redeliver it) and
`ekravo_review_rate_limited_total` is incremented.

The bucket refills at `RATE_LIMIT_PER_MINUTE` tokens per second/60 up to a burst
of `RATE_LIMIT_BURST`; `RATE_LIMIT_ENABLED=false` switches it off. Every refusal,
from any of the three buckets, increments `ekravo_review_rate_limited_total`.

### `GET /api/runtime`

The effective runtime configuration (no secrets).

```json
{
  "mode": "webhook",
  "provider": "Ekravo",
  "provider_url": "https://ekravo.com",
  "models": ["deepseek-api/deepseek-flash"],
  "handle": "ekravo-review",
  "repo_url": "https://github.com/ekravo/Ekravo-review",
  "auto_approve": false,
  "auto_merge": false,
  "auto_merge_method": "merge",
  "web_research": true,
  "web_research_max_queries": 3,
  "workers": 4,
  "max_files": 100,
  "chunk_chars": 120000,
  "context_mode": "off",
  "context_fetch": "auto",
  "context_max_chars": 10000,
  "context_max_total_chars": 30000,
  "dashboard_auth": false
}
```

### `GET|PUT /api/watch`

Read or replace the repository watch list.

`GET` returns `{"all": true, "repos": []}`.

`PUT` takes `{"all": <bool>, "repos": ["owner/repo"]}`; `all` is required and
`repos` is capped at 200 entries. Returns the saved watch list. `400` on bad
JSON, missing `all`, too many repos, or an invalid `owner/repo` name; `405` with
`Allow: GET, PUT` on other methods.

### `GET|POST|PATCH|DELETE /api/learnings`

Repository-scoped rules injected into review prompts.

- `GET /api/learnings?repo=owner/repo` — `repo` required. Returns
  `{"learnings": [ { "id": 1, "repo": "...", "path_glob": "", "text": "...",
  "source": "dashboard", "enabled": true, "hits": 0, "created_at": "..." } ] }`.
- `POST /api/learnings` with `{"repo","text","path_glob"}` — `201 {"id": 7}`.
  `repo` and `text` required.
- `PATCH /api/learnings` with `{"repo","id","text","path_glob","enabled"}` —
  `200 {"ok":true}`; `404` if the rule does not exist.
- `DELETE /api/learnings?repo=owner/repo&id=7` — `200 {"ok":true}`; `404` if not
  found.

`400` is returned for missing `repo`/`id` or an invalid `enabled` value; `405`
with `Allow: GET, POST, PATCH, DELETE` otherwise.

## Shared object shapes

**Review** (`review` in `/api/reviews/{id}`, items in `/api/reviews`):

```
id, repo, pr, title, url, head_sha, review_id, verdict, findings,
model, duration_ms, prompt_tokens, completion_tokens, context_files,
context_chars, context_ms, files, additions, deletions, merged, state,
created_at
```

The findings JSON blob is not returned on the review object; use
`/api/reviews/{id}` for the parsed findings. List items add `severity`, `status`,
and `coverage`. The stored machine block is never part of the review object
itself: the detail and repo+PR responses expose it as `machine`.

**Finding** (`findings` in `/api/reviews/{id}`):

```
file, line, severity (critical|high|medium|low), category, confidence,
title, detail, fix, evidence?, evidence_note?, carried?
```

Category is one of `bug`, `security`, `performance`, `quality`, `test`, `docs`.
`evidence` is present only when the finding was checked against web sources.
The machine-readable block embedded in the posted review body carries a stable
finding `id` and `blocking` flag; see [AGENT_LOOP.md](AGENT_LOOP.md).

**Lifecycle finding** (`findings` in `/api/reviews/{id}/findings`):

```
id, fingerprint, repo, pr, path, line, severity, category, title, body,
evidence, status (open|resolved|waived), waived_by?, waived_at?,
waiver_reason?, review_id, first_seen_sha?, last_seen_sha?,
first_seen_review_id, last_seen_review_id, resolved_review_id, rounds,
created_at, updated_at
```

One row per `(repo, pr, fingerprint)` across review rounds. A repeated
fingerprint updates `last_seen_review_id`, `line`, and `body` instead of
creating a duplicate; a fingerprint absent from a later review of the same pull
request becomes `resolved`. A waived row is excluded from the blocking verdict.

## Errors

| Status | When |
|---|---|
| `400 Bad Request` | Malformed JSON, missing required field, invalid review id or repository name. |
| `401 Unauthorized` | Protected route without a valid bearer token or session, or a webhook with a bad signature. |
| `403 Forbidden` | State-changing dashboard request whose `Origin`/`Referer` host differs from the request host, or is `null`/unparseable: `{"error":"cross-origin request refused"}`. |
| `404 Not Found` | Dashboard disabled, unknown review, unknown learning id, or unknown waiver fingerprint. |
| `405 Method Not Allowed` | Unsupported method; an `Allow` header is sent where relevant. |
| `429 Too Many Requests` | More than 10 failed `POST /api/session` attempts from one client IP within a minute: `{"error":"too many attempts"}` with `Retry-After: 60`. |
| `503 Service Unavailable` | Database unavailable (`/api/health`, `/readyz`), dashboard routes with no usable store (`{"error":"store unavailable"}`), session table full, or the webhook queue is full. The webhook sends `Retry-After: 30`. |

Webhook `401` and `503` are the only cases GitHub itself reacts to: a `503`
triggers redelivery.
