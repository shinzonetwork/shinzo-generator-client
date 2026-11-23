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

# Release builds pass --build-arg VERSION=<tag> and --build-arg ADAPTER=<name>;
# local builds report "dev" and default to the evm adapter.
ARG VERSION=dev
ARG ADAPTER=evm
ARG BUILD_TAGS

WORKDIR /app

# Cache module downloads separately from the source tree.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# gcc and git already ship in the golang image; wasmtime links statically.
# The image keeps the internal binary name /app/block_poster so docker-compose,
# healthchecks, and prod scripts are untouched; only the build path changes.
# The adapter's default config is also staged at a fixed name so the runtime
# stage can COPY it without knowing the adapter, keeping CMD adapter-agnostic.
RUN test -d "cmd/block_poster/${ADAPTER}" || { \
        echo "no source dir for adapter '${ADAPTER}' under cmd/block_poster" >&2; \
        exit 1; \
    } && \
    CGO_ENABLED=1 go build \
        -ldflags="-w -s -X github.com/shinzonetwork/shinzo-generator-client/config.Version=${VERSION}" \
        ${BUILD_TAGS:+-tags="${BUILD_TAGS}"} \
        -o /out/block_poster ./cmd/block_poster/${ADAPTER} && \
    case "${ADAPTER}" in \
        evm) adapter_config=config/config.yaml ;; \
        tron) adapter_config=config/config_tron.yml ;; \
        bitcoin) adapter_config=config/config_bitcoin.yaml ;; \
        *) echo "no default config for adapter '${ADAPTER}'" >&2; exit 1 ;; \
    esac && \
    cp "$adapter_config" /out/config.yaml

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
      org.opencontainers.image.description="${ADAPTER} blockchain generator for Shinzo Network" \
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
# One image per adapter; the chain is chosen at run time. Every shipped
# chain config is included, so the evm image runs Polygon, Avalanche, Celo,
# Kaia or BSC with -config config/config_<chain>.yaml.
COPY config/*.y*ml /app/config/
# The builder stage staged the adapter's default config at a fixed name, so
# this copy stays identical for every adapter and CMD needs no adapter arg.
COPY --from=builder /out/config.yaml /app/config/config.yaml

# Per-chain configs name their own local store (./.defra-<chain>). In the
# container every chain stores under /app/.defra, the path the compose files
# mount as the data volume (keys live beside it in /app/keys), so data
# survives restarts whichever chain the container runs.
ENV DEFRADB_STORE_PATH=/app/.defra \
    SNAPSHOT_DIR=/app/.defra/snapshots

RUN mkdir -p /app/.defra /app/keys /app/logs && \
    touch /app/logs/logfile && \
    chown -R shinzo:shinzo /app

USER shinzo

# health, p2p, graphql
EXPOSE 8080 9171 9181

CMD ["./block_poster", "-config", "config/config.yaml"]
