# Running in production

The binary serves plain HTTP on `ADDR` (default `:8090`). Put TLS in front of
it, keep the SQLite file on persistent storage, and set long random secrets.

## Exposure and TLS

Only publish the reverse proxy; leave `8090` on localhost or a private network.
The webhook URL is `https://YOUR_HOST/webhook`.

Caddy:

    review.example.com {
        reverse_proxy 127.0.0.1:8090
    }

nginx:

    server {
        listen 443 ssl;
        server_name review.example.com;
        # ssl_certificate ...;

        location / {
            proxy_pass http://127.0.0.1:8090;
            proxy_set_header Host $host;
            proxy_set_header X-Forwarded-Proto $scheme;
            proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        }
    }

`X-Forwarded-Proto` also makes the dashboard session cookie `Secure` when TLS
terminates at the proxy.

Tailscale works too: `tailscale serve --bg 8090`, or `tailscale funnel 8090`
for a public HTTPS hostname.

## Checklist before exposing it

- `DASHBOARD_TOKEN` is a long random value (`openssl rand -hex 32`).
- `WEBHOOK_SECRET` is a different long random value.
- `AUTO_APPROVE=false` and `AUTO_MERGE=false` until you trust the output.
  With `AUTO_APPROVE=false` every review event is `COMMENT`, which carries no
  approve/request-changes signal: anything that gates on the review state must
  read the machine block's `status` in the review body (or `status` from
  `/api/reviews`) instead. See [AGENT_LOOP.md](AGENT_LOOP.md).
- The private key is mounted read-only and is not in git.
- `DB_PATH` is on a persistent volume, not inside the container layer.
- The reverse proxy forwards `X-Forwarded-Proto: https`.

### `DASHBOARD_TOKEN` and the loopback rule

The dashboard and `/metrics` fail closed on the **listen** address. With
`DASHBOARD_TOKEN` empty and `ADDR` not loopback (`:8090`, `0.0.0.0:8090`,
`[::]:8090`), startup logs an error and the dashboard and `/metrics` are
disabled, so a public bind is never served unauthenticated.

Binding `ADDR=127.0.0.1:8090` with an empty token keeps the dashboard enabled
for local use, and the process cannot tell whether something in front of it
makes that loopback port reachable from the internet. If you front the bot with
a reverse proxy or tunnel (`proxy_pass http://127.0.0.1:8090`,
`tailscale funnel`), an empty `DASHBOARD_TOKEN` publishes an unauthenticated
admin surface that can read every review and rewrite the watch list. The
loopback bind is not an authentication boundary: set `DASHBOARD_TOKEN`
whenever a proxy, sidecar, or tunnel can reach the port, or leave
`DASHBOARD_ENABLED=false`.

## Ports and the data volume

`ADDR` is the only listen-address setting the binary reads (default `:8090`).
With Docker Compose the container always listens on `8090`; `HOST_PORT` sets the
published host port only:

    HOST_PORT=9090 docker compose up -d

The image runs as UID/GID `10001` and stores state in the `ekravo-data` named
volume, which Docker creates with that ownership, so the non-root process can
write without a host `chown`. If you replace the volume with a `./data:/data`
bind mount, the host directory must be owned by the container user:
`sudo chown -R 10001:10001 ./data`.

## Backups

Review history and learnings live in one SQLite file (WAL mode). The runtime
image has no `sqlite3` binary, so back up from the host. With the default
compose file the database is inside the `ekravo-data` volume; copy it out and
back it up there:

    docker compose stop ekravo-review
    docker compose cp ekravo-review:/data/ekravo-review.db ./ekravo-review.db
    sqlite3 ./ekravo-review.db ".backup 'backup.db'"
    docker compose start ekravo-review

For a bind-mounted `./data` directory, back up the host path directly:

    sqlite3 data/ekravo-review.db ".backup 'backup.db'"

Copying the file while the app runs is only safe if you also copy the `-wal`
and `-shm` sidecars; stopping the container avoids that. Restore by putting the
file back while the app is stopped, then start it. Test a restore before you
need one.

## Upgrades

    git fetch --tags
    git checkout v0.2.0
    VERSION=$(git describe --tags) COMMIT=$(git rev-parse --short HEAD) \
      BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ) docker compose up -d --build

Schema migrations run at startup and are additive, so downgrades keep the new
columns. Run exactly one process per database: this is a single-writer design,
not a horizontally scaled service.

## Health and metrics

- `/healthz` — liveness, no dependencies.
- `/readyz` — returns 503 if SQLite is unavailable.
- `/api/health` — JSON with the build version.
- `/metrics` — Prometheus series. Counters for reviews, findings, auto-merges,
  failures, LLM calls, rate-limited requests, and dashboard triggers, plus a
  review-duration histogram, a `severity`/`category` findings counter, and a
  queue-depth gauge. Served only while the dashboard is enabled:
  it returns 404 when the dashboard is off (no token on a public bind, or
  `DASHBOARD_ENABLED=false`). When `DASHBOARD_TOKEN` is set it also requires
  `Authorization: Bearer <token>`, so configure the scraper accordingly.

## Dashboard

The Reviews view keeps live work in **Now** and **Next**, and lists merged or
closed pull requests under **Done**. Newest-first and repository order are both
server-side, so pagination keeps the order you selected. Pull request state is
recorded from `pull_request` webhooks; after an upgrade, older reviews are
reconciled against GitHub on startup.

The dashboard makes no third-party request at runtime: it ships its own CSS,
JS, and iconography, and uses the system font stack. Its Content-Security-Policy
allows no external origin.

## Review check runs and auto-merge

Every completed review publishes a GitHub check run named `ekravo-review` on the
reviewed head SHA, through the App's checks API:

- `success` when the review found nothing at or above the repository's `block_on`
  severity (waived findings never block);
- `failure` otherwise, with up to 50 annotations (path, line, level, message) for
  the blocking findings — GitHub's per-request cap, so a longer list is truncated
  and the summary says so;
- `neutral` when the review was skipped (an empty diff or only ignored files), so
  a required check reports rather than leaving the pull request stuck on
  "Expected".

A re-review of the same commit updates the existing run instead of adding a
second one. The check run is a reporting signal: if the App lacks the
`checks: write` permission, or GitHub rejects the request, the bot logs a warning
and the review itself still succeeds.

Auto-merge is strict. The bot merges only when GitHub reports `success` for the
head commit's combined status and check runs. A pending or failing verdict
blocks, an unrecognised state blocks, and a repository with no CI configured
(`none`) also blocks: absence of a CI verdict is not evidence of a passing one.
To opt in, configure a CI job or a required check on the commit — the bot's own
`ekravo-review` check counts — and auto-merge resumes.

## Failure behaviour

- A full worker queue returns HTTP `503` with `Retry-After`, so GitHub
  redelivers instead of losing the review.
- If every model section fails, the bot posts a short failure comment on the
  pull request rather than staying silent.
- GitHub `429`, `5xx`, and secondary rate limits are retried with backoff.
  LLM calls fall back through `LLM_MODELS`.
- Duplicate webhook deliveries are deduplicated by GitHub's
  `X-GitHub-Delivery` ID (TTL-bounded). Separately, the work queue coalesces
  jobs per repository and pull request, so the same PR is never reviewed twice
  concurrently and a push during a review runs one more review with the latest
  head.
- Comments authored by bots are ignored for `@handle` commands, which prevents
  loops.

## Data flow

A review sends the diff, selected surrounding code, and pull request metadata
to the LLM endpoint in `LLM_BASE_URL` (Ekravo by default). With
`WEB_RESEARCH=true`, externally checkable claims (versions, CVEs, API
existence) may be sent to the provider's web search; local logic findings are
never sent. Review history, learnings, and the watch list are stored in
`DB_PATH`. The GitHub App private key and webhook secret are only read from the
environment/mounted files and are never written to the database or logs.

## Troubleshooting

- **Dashboard returns 404.** `DASHBOARD_TOKEN` is empty while `ADDR` is not
  loopback, or `DASHBOARD_ENABLED=false`. Set `DASHBOARD_TOKEN`, or bind
  `ADDR=127.0.0.1:8090` for local use. Check the startup log for the error line.
- **Webhook returns 401.** `WEBHOOK_SECRET` is unset or does not match the
  secret configured on the GitHub App. Regenerate both with `openssl rand -hex 32`
  and update the App.
- **Webhook returns 503.** The worker queue is full; GitHub is told to retry with
  `Retry-After: 30`. Raise `WORKERS`/`QUEUE_SIZE`, or reduce review volume.
- **Nothing is reviewed.** The repository is not on the watch list. Open the
  Repositories page, or leave *Watch all repositories* on. In polling mode also
  confirm `GITHUB_REPO` and that `POLL_INTERVAL` has elapsed.
- **`@handle` commands are ignored.** The sender lacks write access and is not in
  `BOT_TRUSTED_LOGINS`; the bot replies with the reason. Bot-authored comments
  are ignored by design.
- **`/metrics` returns 401.** `DASHBOARD_TOKEN` is set; send
  `Authorization: Bearer <token>` from the scraper.
- **`-check` fails.** It prints every problem at once; see the validation list in
  [CONFIGURATION.md](CONFIGURATION.md#validation).

## Releases

Tags build the binary and publish a container image to
`ghcr.io/ekravo/ekravo-review`. The image is built from the same Dockerfile, so
`docker compose up -d --build` and the published image behave identically. Each
`v*` tag also attaches `ekravo-review_<version>_{linux,darwin}_{amd64,arm64}.tar.gz`
and `SHA256SUMS` to the GitHub Release; verify a download with
`sha256sum -c SHA256SUMS`.

New GHCR packages are private by default; if anonymous pulls are required, set
the package visibility to public in its settings, or authenticate with a token
that has `read:packages`.
