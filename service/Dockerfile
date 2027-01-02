# Multi-stage build for the sc-component-observatory service.
#
# Shape follows sc-component-backup's, minus the database CLI tools:
# observatory shells out to nothing. It reads telemetry over cloud APIs
# and keeps its own state in object storage, so the runtime image is
# just the Go binary and CA certificates.
#
# Build args:
#   VERSION   auto-injected by SC on EVERY image build (CalVer
#             "YYYY.MM.DD-<short-sha>" in CI). A deployed binary
#             reporting 0.0.0 means this default leaked through and is
#             a bug — see root CLAUDE.md "How SC builds images".
#   COMMIT    NOT auto-injected. The deploy action exports GITHUB_SHA;
#             the release workflow passes it through.

ARG GOLANG_VERSION=1.27-alpine

# Plain amazonlinux (NOT lambda/provided) so the container's own
# ENTRYPOINT runs directly without lambda-entrypoint.sh demanding a
# handler argument. go-aws-lambda-sdk-style detection is not used here:
# the binary serves plain HTTP on $PORT and AWS Lambda's Function URL
# with RESPONSE_STREAM/BUFFERED fronts it.
#
# Why not the Lambda base image at all: three of its layers begin with
# a tar entry whose path is the empty string, which Yandex Cloud's
# registry rejects outright with "Bad path in image". Observatory is
# meant to deploy to YC too, so the base must be portable from day one
# rather than discovered to be a blocker at slice 6.
ARG RUNTIME_BASE=public.ecr.aws/amazonlinux/amazonlinux:2023

# -----------------------------
# Stage 1 — build the Go binary
# -----------------------------
FROM golang:${GOLANG_VERSION} AS go-builder

# openssh-client is for the private-module fetch below, not for the
# runtime image — stage 2 copies only the binary.
RUN apk add --no-cache ca-certificates git openssh-client

WORKDIR /src

# go.mod routes github.com/FerretDB/FerretDB to the PRIVATE fork
# github.com/simple-container-com/go-embedb, so `go mod download`
# needs a credential. It arrives as a buildx secret mount rather than a
# COPY or a build ARG:
#
#   - a COPY would need the key inside the build context, which is
#     `service/` (see .github/workflows/release.yml) — the key lives at
#     the repo root — and would leave it in this stage's layer;
#   - an ARG is echoed into the build log by any `docker build` front-end
#     that prints the command line.
#
# The mount exists only for the lifetime of the RUN and never becomes a
# layer. Both workflows pass it as
# `secret-files: go_embedb_key=.sc/deploy-keys/go-embedb.pem`, but the
# plaintext reaches that path by two different routes: `release.yml`
# runs `sc secrets reveal --force`, while `pr.yml` writes the file from
# the GO_EMBEDB_DEPLOY_KEY repository secret, so nothing triggered by a
# pull request opens the registry at all. See README.md §Storage.
#
# Deliberately no `# syntax=` directive: the built-in BuildKit frontend
# has handled `--mount=type=secret` for several releases, and pinning an
# external frontend would add a Docker Hub pull to every build.
#
# GOPRIVATE does three things at once: it keeps the module off the
# public proxy (which cannot read a private repo and answers with a
# confusing `invalid version` wrapping git's auth failure), off the
# checksum database, and therefore on the direct git path the insteadOf
# rewrite below redirects to SSH.
ENV GOPRIVATE=github.com/simple-container-com/*

# Dependency layer first so a source-only change does not re-download
# the module cache. The AWS SDK tree is large and slow to fetch.
COPY go.mod go.sum ./
RUN --mount=type=secret,id=go_embedb_key \
      mkdir -p /root/.ssh \
    && ssh-keyscan -t rsa,ecdsa,ed25519 github.com >> /root/.ssh/known_hosts 2>/dev/null \
    && git config --global url."git@github.com:".insteadOf "https://github.com/" \
    && GIT_SSH_COMMAND="ssh -i /run/secrets/go_embedb_key -o IdentitiesOnly=yes" \
       go mod download

COPY . .

ARG VERSION=0.0.0
ARG COMMIT=""
# CGO off for a static binary that runs on any glibc/musl base.
# -trimpath keeps build paths out of the binary; -s -w drop the symbol
# table and DWARF, which is a meaningful size win on a Lambda image.
# -buildvcs=false: go-embedb's build/version/version.go init() panics
# when the git-derived vcs.revision disagrees with commit.txt. In an
# SC build the git tree in /src ≠ what go stamps as vcs.revision.
# Harmless when USE_GOEMBEDB=0 (the dep still links) and required when
# USE_GOEMBEDB=1.
RUN CGO_ENABLED=0 GOOS=linux go build \
      -trimpath \
      -buildvcs=false \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/observatory \
      ./cmd/observatory

# -----------------------------
# Stage 2 — runtime
# -----------------------------
FROM ${RUNTIME_BASE}

# CA bundle is required: every outbound call this service makes is TLS
# (S3, CloudWatch, SecretsManager, YC gRPC).
RUN dnf install -y ca-certificates \
    && dnf clean all \
    && rm -rf /var/cache/dnf

COPY --from=go-builder /out/observatory /usr/local/bin/observatory

# Re-declare after FROM so the labels can see them.
ARG VERSION=0.0.0
ARG COMMIT=""
LABEL org.opencontainers.image.title="sc-component-observatory" \
      org.opencontainers.image.description="SC Component: deploy dashboard, logs and metrics across AWS / GCP / Yandex Cloud / Kubernetes" \
      org.opencontainers.image.source="https://github.com/simple-container-com/sc-component-observatory" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"

ENV PORT=8080
EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/observatory"]
