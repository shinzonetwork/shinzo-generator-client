# Deployment Configuration

This document describes the release pipeline for the generator and how VMs pick up new releases.

## Architecture

```
Push tag <adapter>-v<semver> → GitHub Actions (validate tag → build binary → build image)
    → Push to GHCR (:<tag> + :<adapter>-latest) → GitHub Release
    → Watchtower pulls the floating tag → Container restarts
```

Releases publish only from version tags. Pushes to `main` run the CI test workflow; they never publish images.

## Releasing a version

### Tag format

Two tag shapes trigger a release, both carrying one version line:

```
<adapter>-v<MAJOR.MINOR.PATCH>[-prerelease]     releases one adapter  (release.yml)
v<MAJOR.MINOR.PATCH>[-<stage>[.<N>]]            releases every adapter (release-all.yml)
```

`<stage>` is one of `alpha`, `beta`, `gamma`, `prerelease` or `rc`, and the `.<N>` sequence is optional for each, so `v1.0.0-beta` and `v1.0.0-rc.2` are both unified tags.

Examples: `evm-v1.2.3` and `tron-v0.4.1-rc.1` release a single adapter; `v1.2.3` releases all of them, each under its own `<adapter>-v<semver>` image tag, with one GitHub Release named `v1.2.3` holding every binary.

- The adapter must have a tracked source dir under `cmd/block_poster/` and a tracked default config at `config/config_<adapter>.yaml` (`config/config.yaml` for `evm`). The validator derives both from git, so a new adapter becomes valid as soon as its source dir and config land, with no edit to the Dockerfile or the workflow; the unified release picks it up because its adapter matrix is derived at run time by `mise run release:list-adapters`.
- The version must be semver with an optional prerelease suffix. Build metadata (`+build.1`) is rejected because it would leak into image tags. A prerelease suffix also marks the unified GitHub Release as a prerelease.
- A unified tag allows only the five staged suffixes above. The trigger filter is `v*`, which also matches the retired `v<semver>-<chain>` style (`v0.7.2-ethereum-mainnet`), and a chain name is a valid semver prerelease, so `release:unified-tag-check` rejects any other suffix in the `meta` job before anything is built. Single-adapter tags keep the free-form prerelease because their adapter is already in the name.
- Validate before pushing:

```bash
mise run release:validate-tag evm-v1.2.3
# no argument validates the tag pointing at HEAD
mise run release:unified-tag-check v1.2.3
# checks the unified tag shape and its allowed suffixes
mise run release:list-adapters v1.2.3
# shows which adapters a unified tag would release
mise run release:assert-unreleased v1.2.3
# fails when any adapter has already released this version or a newer one
mise run release:assert-unreleased evm-v1.2.3
# a full tag narrows the check to that adapter
```

### Publish

```bash
git tag evm-v1.2.3
git push origin evm-v1.2.3
```

The workflow then:

1. Compiles all generator binaries as a smoke check.
2. Validates the tag and fails fast with all reasons listed at once.
3. Asserts the version is unreleased and not lower than an already published one, so a release never moves an adapter's images or `<adapter>-latest` pin backwards.
4. Builds `block_poster_<adapter>` with `VERSION=<tag>` injected via ldflags (the shallow CI checkout cannot resolve the pushed tag with `git describe`), then greps the binary for the tag to assert the injection end to end.
5. Logs in to GHCR with the built-in `GITHUB_TOKEN`, then runs `mise run release:build-and-publish-image --registry <registry path> --tag <tag> --adapter <adapter> --config <config path>` in the same step.
6. The task refuses to publish when the immutable `:<tag>` already exists (a rerun of the same Actions run passes `--allow-republish`), then builds the image with `--build-arg VERSION`, `--build-arg ADAPTER` and `--build-arg CONFIG` (the Dockerfile compiles `./cmd/block_poster/<adapter>` and stages `CONFIG` as `config/config.yaml`, so the container command stays adapter-agnostic; local builds may omit CONFIG, in which case the Dockerfile derives `config/config_<adapter>.yaml` by the same convention the validator uses), then pushes `:<tag>` and `:<adapter>-latest` to GHCR.
7. Creates the GitHub Release with the `block_poster_<adapter>` binary attached.
4. Logs in to GHCR with the built-in `GITHUB_TOKEN`, then runs `mise run release:build-and-publish-image --registry <registry path> --tag <tag> --adapter <adapter> --config <config path>` in the same step.
5. The task refuses to publish when the immutable `:<tag>` already exists (a rerun of the same Actions run passes `--allow-republish`), then builds the image with `--build-arg VERSION`, `--build-arg ADAPTER` and `--build-arg CONFIG` (the Dockerfile compiles `./cmd/block_poster/<adapter>` and stages `CONFIG` as `config/config.yaml`, so the container command stays adapter-agnostic; local builds may omit CONFIG, in which case the Dockerfile derives `config/config_<adapter>.yaml` by the same convention the validator uses), then pushes `:<tag>` and `:<adapter>-latest` to GHCR.
6. Creates the GitHub Release with the `block_poster_<adapter>` binary attached.

Releasing every adapter at once works the same way from `v<semver>`: a `meta` job lists the releasable adapters with `mise run release:list-adapters` and runs `mise run release:assert-unreleased` so a version that any adapter has already released, or that is lower than one, fails before anything is built, a matrix job builds and pushes one image per adapter with the same tasks as above, and a final `publish` job collects the binaries and creates one GitHub Release named `v<semver>` with all of them attached. No per-adapter git tags are created: the `<adapter>-v<semver>` name lives on as the image tag and the version baked into each binary, while the git tag stays `v<semver>`. One broken adapter does not cancel the others (`fail-fast: false`); rerun its job from the Actions UI, which passes `--allow-republish` so it may push over the image its own run published.

### Image tags

| Tag | Purpose |
|-----|---------|
| `ghcr.io/shinzonetwork/shinzo-generator-client:<adapter>-v<semver>` | Immutable pin for a specific release (rollback) |
| `ghcr.io/shinzonetwork/shinzo-generator-client:<adapter>-latest` | Floating, moved on every release of that adapter (Watchtower watches this) |

Each image contains the adapter binary plus that adapter's default config. A published `<adapter>-v<semver>` tag is never replaced, and a release is never published below one that exists: `release:assert-unreleased` checks the git tags (its own and the unified ones, in `meta` for unified releases) and rejects both an existing version and a lower one, the build task refuses to push over an existing image tag, and only a rerun of the same Actions run may push again.

> Old per-chain tags (`:v0.6.4-ethereum-mainnet`, `:ethereum-mainnet-latest`) are no longer published. Pin a release with its tag, e.g. `:evm-v1.2.3`.

> Prerelease tags (`-rc.1`) currently publish like any other release and move the floating `<adapter>-latest` tag too.

## Secrets and configuration

**Release workflow:** no repository secrets. It authenticates with the built-in `GITHUB_TOKEN` (`packages: write`, `contents: write`).

**CI test workflow (not needed for deployment):** `GETH_RPC_URL`, `GETH_WS_URL`, `GETH_API_KEY` (unit tests dial an RPC node) and `CODECOV_TOKEN`.

**VM runtime configuration:** lives in the VM's `.env`. `.env.sample` in the repo is the canonical key list, and the compose files interpolate it. The WS dial phase is bounded by `GETH_DIAL_TIMEOUT_SECONDS` (seconds); a WS timeout with HTTP connected starts HTTP-only (warning logged); `0` or negative is unbounded (caller context governs).

## VM Setup

### Prerequisites

- Docker with the compose plugin
- GHCR authentication (`docker login ghcr.io`; a PAT with `read:packages` is enough to pull)
- `.env` file with runtime configuration (copy `.env.sample` and fill in the values)

### Image selection

| Variable | Default | Meaning |
|----------|---------|---------|
| `GENERATOR_IMAGE_TAG` | `evm-latest` | Which generator image tag to pull. Set e.g. `GENERATOR_IMAGE_TAG=evm-v1.2.3` to pin a release; a pinned tag never moves, so Watchtower stops updating until you change it. |

Chain configuration (RPC endpoints, API keys) comes from the same `.env`: `GETH_*` for EVM chains, `TRON_*` for Tron.

### Fresh setup

```bash
bash indexer-prod-setup.sh   # writes ~/docker-compose.yml
# place .env next to it (in ~) so GENERATOR_IMAGE_TAG interpolates
docker compose up -d
```

### Watchtower

Watchtower polls every 5 minutes and restarts the generator when the floating `<adapter>-latest` tag moves. It manages every container on the VM, including the compose sidecar.

```bash
# Login to GHCR (one-time, credentials saved to ~/.docker/config.json)
echo "YOUR_GITHUB_PAT" | docker login ghcr.io -u YOUR_USERNAME --password-stdin

# Start Watchtower
docker run -d \
  --name watchtower \
  --restart unless-stopped \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v ~/.docker/config.json:/config.json:ro \
  -e WATCHTOWER_POLL_INTERVAL=300 \
  -e WATCHTOWER_CLEANUP=true \
  containrrr/watchtower
```

### Manual update (floating tag)

```bash
docker compose pull && docker compose up -d
```

### Rollback (pin a release)

```bash
# In .env, set the previous release tag
GENERATOR_IMAGE_TAG=evm-v1.2.3

docker compose up -d
```

The pinned tag is immutable, so Watchtower has nothing newer to pull until you change it again.

## Troubleshooting

### Check Watchtower logs
```bash
docker logs watchtower --tail 50
```

### Check if Watchtower can pull images
```bash
docker pull ghcr.io/shinzonetwork/shinzo-generator-client:evm-latest
```

### Force immediate update
```bash
docker exec watchtower /watchtower --run-once
```

### Container not updating
- Is `GENERATOR_IMAGE_TAG` pinned? A pinned tag never moves; that is by design. Unset it or set it back to `<adapter>-latest`.
- Is Watchtower running? `docker ps | grep watchtower`
- Are GHCR credentials valid? `cat ~/.docker/config.json`

### Release failed
- Nothing is published when the workflow run for the tag fails; check the run in the Actions tab.
- The validate step prints every reason at once (unknown adapter, malformed version).
- The workflow refuses to publish if the built binary does not contain the tag.
