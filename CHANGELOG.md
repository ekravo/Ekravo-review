# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Security

- Added a private vulnerability reporting policy in `SECURITY.md` with an
  in-scope/out-of-scope list and a hardening checklist.
- Documented the exposure checklist (dashboard token, webhook secret, TLS
  termination, read-only private key) as the precondition for a safe deploy.

### Added

- Community files: `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, issue and pull
  request templates, `CODEOWNERS`, and this changelog.
- Dependabot now groups Go module and GitHub Actions updates, caps open pull
  requests at five, and labels them `dependencies`.

### Changed

- Pinned the build image, `go.mod`, CI, and the docs to Go 1.26.11, so the
  released binary is compiled by the same toolchain CI tests.
- `/metrics` now returns `404` when the dashboard is disabled
  (`DASHBOARD_ENABLED=false`, or an empty `DASHBOARD_TOKEN` on a non-loopback
  bind). This is a breaking change for scrapers that ran with the dashboard
  turned off: enable the dashboard or scrape a different source.
- The dashboard fails closed on a public bind: with `DASHBOARD_TOKEN` empty and
  `ADDR` not loopback, startup logs an error and every dashboard route returns
  `404` instead of serving an unauthenticated UI.
- Each `v*` release now attaches four platform archives
  (`ekravo-review_<version>_{linux,darwin}_{amd64,arm64}.tar.gz`) plus
  `SHA256SUMS`, in addition to the container image.
- `.gitignore` ignores every `*.log` file and the polling watermark
  (`poller-watermark.json`), so runtime state cannot be committed by accident.

## [0.2.0]

### Added

- Dashboard reviews view tracks pull request state from `pull_request`
  webhooks, with **Now** / **Next** / **Done** triage and repository grouping.
- Server-side sorting of reviews by newest or by repository.
- Documented the review queue and dashboard state in `docs/OPERATIONS.md`.

### Changed

- Dropped the package visibility step from the release workflow.
- GitHub Actions bumps: `actions/checkout` 4 to 7, `actions/setup-go` 5 to 7,
  `docker/build-push-action` 6 to 7, `docker/metadata-action` 5 to 6,
  `docker/setup-buildx-action` 3 to 4.
- Bumped the build image to Go 1.27.2-alpine and `gotreesitter` 0.55.1 to
  0.56.0.

## [0.1.0]

Initial release.

### Added

- Self-hosted AI reviewer for GitHub pull requests in a single Go binary with a
  SQLite store.
- Repository context retrieval (`CONTEXT_MODE=off|shadow|on`) and per-repo
  learnings.
- Web evidence checks for version and CVE claims (`WEB_RESEARCH`).
- A hidden, versioned machine block in every review with a stable status enum
  and finding IDs, so coding agents can gate on `status`.
- Repository watch list and a Repositories page listing every installation's
  repositories.
- GitHub App support that resolves the installation per repository, with a
  read-only secrets mount in Docker.
- Ekravo as the recommended default LLM provider, with a model failover chain.
- A Now/Next triage board on the Reviews page.
- Hardened the bot for real deployments: stricter secret handling, safer
  defaults, and clearer failure paths.
- CI and release workflows can be run manually, and the container image is
  published publicly on release.

[Unreleased]: https://github.com/ekravo/Ekravo-review/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/ekravo/Ekravo-review/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/ekravo/Ekravo-review/releases/tag/v0.1.0
