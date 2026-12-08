# Multi-stage build for the Shinzo Network generator client.
#
# CGO must stay enabled: the evm adapter pulls in lens/host-go's wasmtime
# runtime, which is cgo-only. wasmtime-go vendors its own prebuilt static
# libraries, so nothing WASM-related needs installing here, no wasmer, no
# wasmtime CLI, no headers. Verified with `go list -deps ./cmd/block_poster/evm`:
# wasmtime-go and wazero are in the graph, wasmer is not in go.mod at all.
# CGO_ENABLED=1 is kept for every adapter: harmless without a cgo dependency
# and it matches the glibc-based runtime image below.

# Stage 1: build
FROM golang:1.27.3-bookworm AS builder

# Release builds pass --build-arg VERSION=<tag>, --build-arg ADAPTER=<name>
# and --build-arg CONFIG=<path to the adapter's default config>; local builds
# report "dev" and default to the evm adapter with its default config.
ARG VERSION=dev
ARG ADAPTER=evm
ARG CONFIG=config/config.yaml
ARG BUILD_TAGS

WORKDIR /app

# Cache module downloads separately from the source tree.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# gcc and git already ship in the golang image; wasmtime links statically.
# The image keeps the internal binary name /app/block_poster so docker-compose,
# healthchecks, and prod scripts are untouched; only the build path changes.
# The adapter's default config is passed as CONFIG (the release validator
# looks it up per adapter) and staged at a fixed name so the runtime stage
# can COPY it without knowing the adapter, keeping CMD adapter-agnostic.
# Both inputs are checked before the compile so a bad value fails in
# seconds, and the adapter field on the config keeps a binary from being
# paired with another adapter's config when CONFIG is left at its default.
# The field match is anchored to the key and the end of the value so a
# commented-out line or an adapter whose name merely extends another's
# ("evmx" vs "evm") cannot satisfy the check.
RUN test -d "cmd/block_poster/${ADAPTER}" || { \
        echo "no source dir for adapter '${ADAPTER}' under cmd/block_poster" >&2; \
        exit 1; \
    } && \
    test -f "${CONFIG}" || { \
        echo "default config '${CONFIG}' not found in the build context" >&2; \
        exit 1; \
    } && \
    grep -Eq "^[[:space:]]*adapter:[[:space:]]*[\"']?${ADAPTER}[\"']?([[:space:]]|#|\$)" "${CONFIG}" || { \
        echo "default config '${CONFIG}' is not for adapter '${ADAPTER}'" >&2; \
        exit 1; \
    } && \
    CGO_ENABLED=1 go build \
        -ldflags="-w -s -X github.com/shinzonetwork/shinzo-generator-client/config.Version=${VERSION}" \
        ${BUILD_TAGS:+-tags="${BUILD_TAGS}"} \
        -o /out/block_poster ./cmd/block_poster/${ADAPTER} && \
    cp "${CONFIG}" /out/config.yaml

# Stage 2: runtime
# bookworm-slim matches the builder's glibc exactly, which a cgo binary needs.
FROM debian:bookworm-slim

ARG BUILD_DATE
ARG VCS_REF
ARG VERSION=dev
# ARGs are stage-scoped, so the adapter must be redeclared here for the
# description label below to interpolate it.
ARG ADAPTER=evm

LABEL maintainer="Shinzo Network <team@shinzo.network>" \
      org.opencontainers.image.title="Shinzo Network Generator" \
      org.opencontainers.image.description="Blockchain generator for Shinzo Network (${ADAPTER})" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.revision="${VCS_REF}" \
      org.opencontainers.image.source="https://github.com/shinzonetwork/shinzo-generator-client"

# ca-certificates for TLS to the RPC node; curl only for the compose healthcheck.
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && rm -rf /var/lib/apt/lists/*

# uid/gid 1001 is what docker-compose-prod.yml runs as and what the
# ~/shinzo-data volumes are chowned to.
RUN groupadd -g 1001 shinzo && useradd -u 1001 -g shinzo -m shinzo

WORKDIR /app

COPY --from=builder /out/block_poster /app/block_poster
# GraphQL collections are go:embed-ed into the binary; only the YAML is needed.
# The builder stage staged the adapter's default config at a fixed name, so
# this copy stays identical for every adapter and CMD needs no adapter arg.
COPY --from=builder /out/config.yaml /app/config/config.yaml

RUN mkdir -p /app/.defra /app/keys /app/logs && \
    touch /app/logs/logfile && \
    chown -R shinzo:shinzo /app

USER shinzo

# health, p2p, graphql
EXPOSE 8080 9171 9181

CMD ["./block_poster", "-config", "config/config.yaml"]
