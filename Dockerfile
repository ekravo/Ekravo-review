# Toolchain pinned to the version in go.mod, ci.yml (GO_VERSION) and README.md.
# Bumping Go means bumping all four files together.
FROM golang:1.26.11-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/ekravo/Ekravo-review/v2/internal/version.Version=${VERSION} -X github.com/ekravo/Ekravo-review/v2/internal/version.Commit=${COMMIT} -X github.com/ekravo/Ekravo-review/v2/internal/version.Date=${BUILD_DATE}" \
    -o /out/ekravo-review ./cmd/ekravo-review

# git is required for monorepo partial clones and sparse checkout. The binary
# itself is static; the shell is only present for git's helpers.
#
# The runtime user has a fixed UID/GID (10001) so a host bind mount can be
# chowned to it: `sudo chown -R 10001:10001 ./data`. The default compose file
# uses a named volume instead, which inherits this ownership automatically.
FROM alpine:3.24

# OCI labels: GHCR uses org.opencontainers.image.source to link the package to
# the repository, and the licence label so the package page shows MIT.
LABEL org.opencontainers.image.title="Ekravo Review" \
      org.opencontainers.image.description="AI code review bot for GitHub pull requests" \
      org.opencontainers.image.source="https://github.com/ekravo/Ekravo-review" \
      org.opencontainers.image.url="https://github.com/ekravo/Ekravo-review" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.vendor="Ekravo"

RUN apk add --no-cache git ca-certificates \
    && addgroup -S -g 10001 ekravo \
    && adduser -S -u 10001 -G ekravo -h /data ekravo \
    && mkdir -p /data/.ekravo-context \
    && chown -R ekravo:ekravo /data

COPY --from=build /out/ekravo-review /usr/local/bin/ekravo-review

WORKDIR /data
USER 10001:10001
EXPOSE 8090

ENV DB_PATH=/data/ekravo-review.db \
    CONTEXT_CACHE_DIR=/data/.ekravo-context \
    ADDR=:8090
ENTRYPOINT ["ekravo-review"]
