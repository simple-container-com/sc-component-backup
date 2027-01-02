# Multi-stage build for the sc-component-backup service.
#
# Shape cribbed from forge-notifier/Dockerfile:
#   1. Node builder — compile the React SPA into service/internal/ui/dist.
#   2. Go builder — build the Go binary with the SPA embedded via
#      //go:embed all:dist.
#   3. Lambda runtime — public.ecr.aws/lambda/provided:al2023 as the
#      final base; the binary runs under aws-lambda-go's lambda runtime
#      or as a standalone HTTP server when PORT is set (both shapes work
#      because go-aws-lambda-sdk's sdkservice detects the environment).
#
# Build args:
#   - VERSION    (auto-injected by SC per fleet CLAUDE.md "How SC builds images")
#   - COMMIT     (operator-declared under client.yaml image.build.args — see
#                 sc-auto-inject-github-sha-and-repository-build-args roadmap item)
#   - REVISION   (same)
#
# NO Dockerhub push from this repo's CI — see root CLAUDE.md for why. The
# `docker build` is run at smoke time (local or on the target VPS) with
# `docker load` of the resulting image.

ARG GOLANG_VERSION=1.27-alpine
ARG NODE_VERSION=22-alpine
# Plain amazonlinux:2023 (NOT lambda/provided:al2023) so the container's
# own ENTRYPOINT runs directly without lambda-entrypoint.sh demanding a
# handler-arg on container start. go-aws-lambda-sdk detects Lambda from
# AWS_LAMBDA_FUNCTION_NAME env and switches to the Lambda runtime API
# itself; outside Lambda the binary serves plain HTTP on $PORT. Same
# shape every forge-* service uses (see forge-notifier/Dockerfile).
ARG RUNTIME_BASE=public.ecr.aws/amazonlinux/amazonlinux:2023

# -----------------------------
# Stage 1 — Build the SPA
# -----------------------------
FROM node:${NODE_VERSION} AS ui-builder

WORKDIR /ui
COPY internal/ui/package.json ./
COPY internal/ui/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY internal/ui/ ./
RUN npm run build:prod

# -----------------------------
# Stage 2 — Build the Go binary
# -----------------------------
FROM golang:${GOLANG_VERSION} AS go-builder

# openssh-client is for the private-module fetch below, not for the
# runtime image — the runtime stage copies only the binary.
RUN apk add --no-cache ca-certificates git make openssh-client

WORKDIR /src

# go.mod routes github.com/FerretDB/FerretDB to the PRIVATE fork
# github.com/simple-container-com/go-embedb, so `go mod download` needs
# a credential. It arrives as a buildx secret mount rather than a COPY
# or a build ARG:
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
# GOPRIVATE does three things at once: it keeps the module off the public
# proxy (which cannot read a private repo and answers with a confusing
# `invalid version` wrapping git's auth failure), off the checksum
# database, and therefore on the direct git path the insteadOf rewrite
# below redirects to SSH.
ENV GOPRIVATE=github.com/simple-container-com/*

# Copy module files first for layer-cache friendliness.
COPY go.mod go.sum* ./
RUN --mount=type=secret,id=go_embedb_key \
      mkdir -p /root/.ssh \
    && ssh-keyscan -t rsa,ecdsa,ed25519 github.com >> /root/.ssh/known_hosts 2>/dev/null \
    && git config --global url."git@github.com:".insteadOf "https://github.com/" \
    && GIT_SSH_COMMAND="ssh -i /run/secrets/go_embedb_key -o IdentitiesOnly=yes" \
       go mod download

COPY . .
# Overwrite internal/ui/dist with the compiled SPA from stage 1.
COPY --from=ui-builder /ui/dist ./internal/ui/dist

ARG VERSION=dev
ARG COMMIT=dev
ARG REVISION=dev

RUN CGO_ENABLED=0 GOOS=linux go build \
      -trimpath -buildvcs=false \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.revision=${REVISION}" \
      -o /out/backup ./cmd/backup

# -----------------------------
# Stage 3 — Runtime
# -----------------------------
FROM ${RUNTIME_BASE} AS runtime

LABEL org.opencontainers.image.title="SC Component Backup"
LABEL org.opencontainers.image.source="https://github.com/simple-container-com/sc-component-backup"
LABEL org.opencontainers.image.licenses="MIT"

# Russian CA carry-over from forge-notifier — placeholder directory, no
# certs yet. Real components talking to api.giga.chat / ngw.devices.sberbank.ru
# add the .crt files here + an update-ca-trust step.
COPY build/ca/ /etc/pki/ca-trust/source/anchors/

# Database CLI tools — the drivers shell out to mongodump / mongorestore,
# pg_dump / pg_restore, mariadb-dump / mariadb. Lambda's provided:al2023
# base has yum/dnf but no DB clients; install:
#   - mongodb-database-tools (prebuilt tarball from MongoDB)
#   - postgresql18 client (PG 18 server compatibility)
#   - mariadb client (al2023 default repo)
#
# Image size cost: ~90 MB (dominated by mongodb-database-tools). mongodump
# is shipped as a standalone binary — no gpg verification step here;
# prod should wire checksum verification once the bundle flips to a
# vendored artefact under build/tools/.
ARG MONGO_TOOLS_VERSION=100.20.1
RUN dnf install -y tar gzip postgresql18 mariadb105 \
    && dnf clean all && rm -rf /var/cache/dnf \
    && curl -fsSL -o /tmp/mdbt.tgz \
         "https://fastdl.mongodb.org/tools/db/mongodb-database-tools-amazon2023-x86_64-${MONGO_TOOLS_VERSION}.tgz" \
    && tar -xzf /tmp/mdbt.tgz -C /tmp \
    && mv /tmp/mongodb-database-tools-*/bin/mongodump /usr/local/bin/ \
    && mv /tmp/mongodb-database-tools-*/bin/mongorestore /usr/local/bin/ \
    && rm -rf /tmp/mdbt.tgz /tmp/mongodb-database-tools-*

# Verify the tools landed. Fail the build early if any is missing —
# the smoke's backup-now call would otherwise 500 at runtime with
# "mongodump: not found".
RUN mongodump --version | head -1 \
    && pg_dump --version | head -1 \
    && mariadb-dump --version | head -1

# The lambda base image's default WORKDIR would be /var/task; on plain
# amazonlinux we just drop the binary under /app and ENTRYPOINT it.
WORKDIR /app
COPY --from=go-builder /out/backup /app/backup
RUN chmod 555 /app/backup

# For plain-HTTP mode (non-Lambda), $PORT is honoured by the service.
ENV PORT=8080
EXPOSE 8080

# Lambda invokes this entrypoint directly; go-aws-lambda-sdk's sdkservice
# detects the Lambda runtime from AWS_LAMBDA_FUNCTION_NAME + joins the
# Lambda runtime API itself (no lambda-entrypoint.sh wrapper needed).
# Outside Lambda the same binary serves HTTP on $PORT.
ENTRYPOINT ["/app/backup"]
