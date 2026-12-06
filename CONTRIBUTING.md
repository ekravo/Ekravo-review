# Contributing

Thanks for helping improve Ekravo Review. This is a small, single-binary Go
project; the fastest contributions are focused bug fixes, tests, and
documentation corrections that match the code.

## Before you start

- Open an issue before a non-trivial change (new behaviour, config surface,
  routes, or a refactor). It is cheaper to agree on the shape first.
- Read [docs/OPERATIONS.md](docs/OPERATIONS.md) and
  [docs/AGENT_LOOP.md](docs/AGENT_LOOP.md) so you understand how a review runs
  and what the machine-readable contract guarantees.
- Security issues do not go in a public issue — see [SECURITY.md](SECURITY.md).

## Development setup

You need Go 1.26.11+ (see `go.mod`).

    cp .env.example .env
    # set GITHUB_APP_ID, GITHUB_APP_PRIVATE_KEY_PATH, LLM_API_KEY
    make check

## Build and test

    make build      # bin/ekravo-review
    make test       # go test -race ./...
    make lint       # go vet ./... and gofmt -l .
    make vuln       # govulncheck

`go test -race ./...` is the bar: a change is not ready until the race build is
green. `make lint` and `make vuln` are the two-command pre-push gate; run both.
Every change to source behaviour needs a test that fails without it.

## Code style

- `gofmt` clean and `go vet` clean, no exceptions.
- Use the standard library `log/slog` for logging, as the rest of the tree does.
- No new dependencies without a stated reason in the PR. The project ships as a
  single static Go binary with a SQLite file, and dependencies erode that.

## Documentation

Any change to an environment variable, command-line flag, HTTP route, or bot
command must update these files together, in the same PR:

- `docs/CONFIGURATION.md`
- `docs/API.md`
- `.env.example`

Do not document a key, flag, or route the code does not actually read.

## Commit and pull request conventions

- Imperative subject line (`Add retry backoff`, not `Added ...`); explain *why*
  in the body.
- Keep the diff focused. Include tests for new behaviour.
- Fill in the pull request template checklist.
- Add an entry under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md). Group it
  under Added / Changed / Fixed / Security as appropriate.

## Reviews

Ekravo Review reviews its own pull requests. The done-condition is the machine
block described in [docs/AGENT_LOOP.md](docs/AGENT_LOOP.md): gate on `status`,
resolve blocking findings, and do not loop on non-blocking notes.
