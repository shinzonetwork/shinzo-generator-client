# Replay Testing — Hot Tip-Indexing Acceptance

Answers the question **"can we index a chain's blocks at the tip"** with a hard,
repeatable verdict: capture real blocks once, replay them through the
production pipeline and orchestration on any machine, and assert the
effective per-block interval stays within the chain's block time (12 seconds on Ethereum;
450 ms on BSC mainnet since the Fermi hardfork in January 2026;
3 seconds on Tron mainnet; 10 minutes on Bitcoin mainnet, 200 ms per slot on Solana mainnet since the slot-time reduction completed in
October 2026).

```
capture (one-time, needs a real endpoint)          acceptance (mise run ethereum-replay)
┌─────────────┐  eth_getBlockByNumber + receipts   ┌──────────────────────────────────┐
│             │ ─────────────────────────────────► │ fixture JSON                     │
│ cmd/        │                                    │ replay/testdata/                 │
│ fetch_blocks│                                    │ (gitignored, per-machine)        │
└─────────────┘                                    └──────────────┬───────────────────┘
                                                                  │ verbatim responses
                                                                  ▼
                                                   ┌──────────────────────────────────┐
                                                   │ mock JSON-RPC server             │
                                                   └──────────────┬───────────────────┘
                                                                  │
                                                                  ▼
                                                   the generator's ConcurrentBlockProcessor
                                                   (workers from config.yaml)
                                                                  │
                                                                  ▼
                                                   Fetcher → Converter → BlockHandler.Store
                                                                  │
                                                                  ▼
                                                   effective per-block interval ≤ target?
                                                   (hard assert)
```

## 1. Capture a fixture (one-time)

```sh
export GETH_RPC_URL=https://your-node-archival-node:8545   # GETH_* names are historical — any JSON-RPC endpoint works, but it must be ARCHIVAL (see below)
export GETH_API_KEY=...                          # optional
export GETH_API_KEY_TYPE=x-api-key               # optional header name

mise run build-all                     # produces ./bin/block_poster, ./bin/fetch_blocks, ./bin/build_schema (mise loads .env itself)
./bin/fetch_blocks --chain ethereum --network mainnet --from 24001000 --to 24001150

mise run replay-fetch                  # same, via go run (100 blocks ending at the current tip)
mise run replay-fetch --from 1000 --to 1099  # explicit range
go run ./cmd/fetch_blocks --chain ethereum --network mainnet --out my_fixture.json  # custom path
go run ./cmd/fetch_blocks --chain arbitrum --network mainnet  # any EVM-compatible chain
```

### Tron (wallet API capture)

```sh
export TRON_RPC_URL=https://api.trongrid.io           # java-tron FullNode wallet-API base URL (TronGrid serves full history by height)
export TRON_API_KEY=...                               # optional, recommended to avoid TronGrid rate limits
export TRON_API_KEY_TYPE=tron-pro-api-key             # optional header name override

mise run replay-fetch --chain tron --adapter tron     # 100 blocks ending at the current tip
mise run replay-fetch --chain tron --adapter tron --from 52700000 --to 52700099                               
go run ./cmd/fetch_blocks --chain tron --network mainnet --adapter tron --out my_fixture.json
```

The Tron capture backend (`--adapter tron`) speaks the java-tron wallet API:
tip via `/wallet/getnowblock`, blocks via `/wallet/getblockbynum`, receipts via
`/wallet/gettransactioninfobyblocknum` (recorded as `receipt_mode: "block"` -
the wallet API has a single per-block receipts endpoint and no batch/per-tx
duality). Retries, backoff, interrupt handling, partial fixtures, atomic
writes, and redaction are shared with the EVM path unchanged.

- **No archival-node caveat**: TronGrid serves full block and receipt history
  by height, so arbitrary historical ranges capture fine on a public endpoint.
- **Block numbers are decimal**: the wallet API has no hex encoding, so
  `number` holds a decimal height (`"52700235"`) where the EVM modes hold a
  hex quantity; the on-disk envelope is identical and the chain label
  distinguishes the encoding.
- **Receipt-count validation**: the capture accepts a block only when the
  node returns one receipt per transaction, so the replay never times a block
  without its receipt work.
- **Near-tip lag retries**: a capture ending at the tip can race a load
  balancer that answers from a node which has not indexed the newest height
  yet (an empty block object, or zero receipts for a block that has
  transactions). Those answers retry up to 3 times with backoff (about one
  Tron block interval) before the block fails.
- **Failed captures keep their work**: a hard failure mid-capture salvages
  the blocks captured before it into a partial fixture (as `capture_partial:
  true`) and still exits non-zero, the same way an interrupt does.

### Solana (JSON-RPC capture)

```sh
export SOLANA_RPC_URL=https://your-solana-endpoint            # any Solana JSON-RPC endpoint; full nodes hold days of ledger, so a near-tip capture works anywhere
export SOLANA_API_KEY=...                                     # optional
export SOLANA_API_KEY_TYPE=x-api-key                          # optional header name override (empty keeps the x-api-key fallback)
export SOLANA_COMMITMENT=confirmed                            # optional; the shipped config's commitment

mise run replay-fetch  --chain solana --adapter solana         # 100 slots ending at the confirmed tip
mise run replay-fetch  --chain solana --adapter solana from=300000000 to=300000099
go run ./cmd/fetch_blocks --chain solana --network mainnet --adapter solana --out my_fixture.json
```

The Solana capture backend (`--adapter solana`) speaks Solana JSON-RPC: tip
via `getSlot`, blocks via `getBlock` with the exact production call shape
(`encoding: base64`, `transactionDetails: full`, `rewards: true`,
`maxSupportedTransactionVersion: 1`), so the fixture bytes decode identically
through the SDK when the replay mock serves them verbatim. Retries, backoff,
interrupt handling, partial fixtures, atomic writes, and redaction are shared
with the EVM path unchanged.

- **There is no receipts call**: the full-fidelity `getBlock` response embeds
  every transaction's metadata (logs, inner instructions, token balances) and
  the block rewards, so a fixture entry carries `receipt_mode: "embedded"`
  and a null `receipts` field.
- **Only produced slots are recorded**: a Solana leader may miss a slot, and
  the capture records nothing for it, so the fixture holds exactly the slots
  the chain filled and gaps between entries are chain skips. The affirmative
  skip answers (`-32007`, `-32009`) end the slot immediately; the ambiguous
  spellings (null result, `-32004`) retry a bounded few times first (about
  one block interval in total) in case a load-balanced endpoint was simply
  behind, then end the slot without an entry. The replay mock serves the
  null `getBlock` result for any slot absent from the fixture, which funnels
  into the same production skip classification as the node's original answer.
- **Alpenglow note**: Votor has been live on mainnet since October 21, 2026,
  and under it `confirmed` and `finalized` describe the same state, so the
  default `confirmed` capture commitment records finalize-state blocks.
  Alpenglow's 150 ms figure is finality latency, not block cadence; the
  cadence the acceptance gate keys off is the slot time, 200 ms since the
  reduction completed in October 2026. Skipped slots still exist under
  Votor (skip votes and certificates), just rarer.
- **Ledger floor caveat**: unlike Tron, a full node prunes old blocks. Near-tip
  captures (the default 100-slot window) work on any endpoint; a capture that
  reaches below the node's ledger floor fails naming it, so recapture a higher
  range. Deep historical captures need an archive endpoint, which the capture
  CLI does not wire.
- **Slot numbers are decimal**: Solana has no hex encoding, so `number` holds
  a decimal slot like the Tron modes hold a decimal height; the on-disk
  envelope is identical and the chain label distinguishes the encoding.
### Bitcoin (Core JSON-RPC capture)

```sh
export BITCOIN_RPC_URL=http://your-node:8332            # Bitcoin Core JSON-RPC endpoint (HTTP POST)
export BITCOIN_RPC_USER=...                             # basic-auth pair, or BITCOIN_API_KEY below
export BITCOIN_RPC_PASSWORD=...
export BITCOIN_API_KEY=...                              # hosted providers only (Core itself has no key header)
export BITCOIN_API_KEY_TYPE=x-api-key                   # optional header name override

mise run replay-fetch --chain bitcoin --adapter bitcoin               # 100 blocks ending at the current tip
mise run replay-fetch --chain bitcoin --adapter bitcoin --from 900000 --to 900049
go run ./cmd/fetch_blocks --chain bitcoin --network mainnet --adapter bitcoin --out my_fixture.json
```

The Bitcoin capture backend (`--adapter bitcoin`) speaks Bitcoin Core's JSON-RPC
1.0 dialect: the tip via `getblockcount`, the height-to-hash index via
`getblockhash`, and the block body via `getblock` verbosity 3 (the parsed shape
the production adapter indexes: per-input prevout undo data and
per-transaction fees). Retries, backoff, interrupt handling, partial fixtures,
atomic writes, and redaction are shared with the EVM path unchanged.

- **No receipts exist**: Bitcoin has no receipt pass, so each fixture block
  records `receipt_mode: "none"` with empty receipts; the fixture envelope
  stays identical across adapters.
- **Block numbers are decimal**, like the Tron mode.
- **Verbatim and echo-checked**: the capture stores the verbosity-3 result
  bytes verbatim and verifies the body's `hash`/`height` echo the requested
  pair, so a fixture can never pair a height with the wrong block.
- **Near-tip lag retries**: a load balancer can answer `getblockhash` with
  Core's -8 "Block height out of range" for a height another backend node has
  not indexed yet; that shape retries a bounded few times with backoff
  (seconds, not one 10-minute block interval). Any other answer fails the
  block, and the partial-fixture salvage keeps the earlier ones.
- **Deep ranges need prune=0**: tip-adjacent captures work on any node, but a
  pruned node answers "Block not available (pruned data)" for undo data below
  its prune height, so an explicit historical range needs a full (prune=0)
  node.
- **Fixture weight**: a verbosity-3 mainnet block serializes to megabytes
  (thousands of transactions with inputs and outputs), so the 100-block
  default capture is a large file and a long replay; explicit 20-50 block
  ranges are a sensible first capture.

Semantics:

- **Archival node required**: an arbitrary historical block range needs full
  receipt/state history, which pruned/full nodes only serve near the tip.
  Pointing `GETH_RPC_URL` at a non-archival node fails deeper captures with
  null blocks or missing receipts.
- **Chain agnostic**: the required `--chain` and `--network` flags only label
  the fixture and derive its filename (no defaults: a silently prefilled chain
  would name the fixture after a chain the suite's glob never finds); the
  capture is plain EVM-compatible JSON-RPC, so any compatible endpoint works.
- Stores the node's `eth_getBlockByNumber(full=true)` and receipt result bytes
  **verbatim**, so the replay mock serves exactly what the node served.
- Prefers `eth_getBlockReceipts`; falls back to per-transaction
  `eth_getTransactionReceipt` when the node rejects the batch call (recorded
  as `receipt_mode` per block).
- Retries transport errors and HTTP 429/5xx with `Retry-After`/exponential
  backoff (500 ms doubling, capped at 8 s); 250 ms between requests by default
  (`--delay`).
- **Interrupt- and failure-aware**: SIGINT/SIGTERM saves what was captured so
  far as a partial fixture (`capture_partial: true` in the meta); a hard
  capture failure salvages the same way and still exits non-zero.
- Saves atomically (temp file + rename).
- Fixtures land in the shared `replay/testdata/` directory named
  `<chain>_blocks_<from>_<to>.json` (`ethereum_blocks_4901_5000.json`), so fixtures
  for other chains coexist side by side. The name is derived from the
  fixture's final range at save time, so an interrupted capture is saved as
  `<chain>_blocks_<from>_<last-captured>_partial.json`: it never promises
  blocks the file does not contain.
- Endpoint URLs and API keys are **never written** into the fixture.

## 2. Run the acceptance suite

```sh
mise run ethereum-replay      # Ethereum suite (ETHEREUM_* env vars)
mise run bsc-replay           # BSC suite (BSC_* env vars)
mise run tron-replay          # Tron suite (TEST_TRON_* env vars)
mise run solana-replay         # Solana suite (TEST_SOLANA_* env vars)
mise run bitcoin-replay       # Bitcoin suite (TEST_BITCOIN_* env vars)
```

The suites share one implementation. The chain-agnostic harness (timing
collection, report format, verdicts, background services, config
bootstrapping) lives in `replay/harness_helpers.go` behind the `acceptance`
build tag and is imported only by tests; it is contiguous-range machinery,
because EVM and Tron never leave a gap in their block ranges. The Solana
suite keeps its gap-aware counterparts (a chain-skipped slot produces no
timing sample and is a legal gap in the store) locally in `replay/solana/`,
where its fixture spans skipped slots. `replay/evm/`
carries the EVM mock
JSON-RPC node, the fixture handling, and the per-chain specs and test entry
points (`ethereum_replay_test.go`, `bsc_replay_test.go`); `replay/tron/`
carries the same shape for the Tron wallet API (mock serving
`/wallet/*` and `/walletsolidity/*` fixture bytes verbatim, decimal
block numbers, and the `TestTronReplayAcceptance` entry point); `replay/bitcoin/`
carries the same shape for Bitcoin Core (a mock serving `getblock*` fixture
bytes verbatim in Core's JSON-RPC 1.0 dialect, decimal block numbers, and the
`TestBitcoinReplayAcceptance` entry point).

- Build tag `acceptance`: excluded from `go test ./...` and CI, like the live
  suites.
- Fixture resolution: `ETHEREUM_REPLAY_FIXTURE` env wins; otherwise the newest
  `replay/testdata/ethereum_blocks_*.json` is used. **Missing fixture →
  the test skips** with regeneration instructions.
- `ETHEREUM_REPLAY_MAX_BLOCKS=50` caps the sample for slow hosts.
- `ETHEREUM_TARGET_BLOCK_TIME=10s` overrides the target block interval (e.g. to
  stress a slow host against a tighter gate); the default is `12s`, Ethereum
  mainnet's block time.
- `ETHEREUM_REPLAY_PRUNER=off` / `ETHEREUM_REPLAY_SNAPSHOT=off` disable the background
  services (both are on by default, see below).
- `ETHEREUM_REPLAY_PRUNER_INTERVAL_SECONDS` (10), `ETHEREUM_REPLAY_PRUNER_MAX_BLOCKS`
  (50), `ETHEREUM_REPLAY_SNAPSHOT_INTERVAL_SECONDS` (10),
  `ETHEREUM_REPLAY_SNAPSHOT_BLOCKS_PER_FILE` (50) tune the services' forced-fast
  cadence and retention.

The BSC suite mirrors every knob with the `BSC_*` prefix:
`BSC_REPLAY_FIXTURE`, `BSC_REPLAY_MAX_BLOCKS`, `BSC_TARGET_BLOCK_TIME`
(default `450ms` since the Fermi hardfork; e.g. `750ms` for a Maxwell-era
fixture), `BSC_REPLAY_PRUNER`, `BSC_REPLAY_PRUNER_INTERVAL_SECONDS`,
`BSC_REPLAY_PRUNER_MAX_BLOCKS`, `BSC_REPLAY_SNAPSHOT`,
`BSC_REPLAY_SNAPSHOT_INTERVAL_SECONDS`, `BSC_REPLAY_SNAPSHOT_BLOCKS_PER_FILE`
(same defaults as Ethereum), and boots from the shipped
`config/config_bsc.yaml`.

The Tron suite mirrors every knob with the `TEST_TRON_*` prefix:
`TEST_TRON_REPLAY_FIXTURE`, `TEST_TRON_REPLAY_MAX_BLOCKS`,
`TEST_TRON_TARGET_BLOCK_TIME` (default `3s`, Tron mainnet's block interval),
`TEST_TRON_REPLAY_PRUNER`, `TEST_TRON_REPLAY_PRUNER_INTERVAL_SECONDS`,
`TEST_TRON_REPLAY_PRUNER_MAX_BLOCKS`, `TEST_TRON_REPLAY_SNAPSHOT`,
`TEST_TRON_REPLAY_SNAPSHOT_INTERVAL_SECONDS`,
`TEST_TRON_REPLAY_SNAPSHOT_BLOCKS_PER_FILE`
(same defaults as Ethereum), and boots from the shipped
`config/config_tron.yaml`. Unlike `ETHEREUM_*`/`BSC_*`, the Tron knobs
deliberately live outside the chain's config namespace: `TRON_*` is reserved
for the connection vars the config loader reads, and the env scrub unsets
every `TRON_*` var like `GETH_*` so a developer `.env` cannot leak into the
measurement. The `TEST_TRON_*` namespace sits beyond that scrub, so
`ResolveReplayServices` reads the suite's kill-switches and tuning knobs as
intended. The endpoint hook zeroes the Tron section (`tron.node_url` points
at the mock, `solidity_url` empty resolves `/walletsolidity/*` to the same
host, which the mock serves).

The Solana suite mirrors every knob with the `TEST_SOLANA_*` prefix (the same
reasoning as Tron: `SOLANA_*` is the config loader's connection namespace and
joins the scrub): `TEST_SOLANA_REPLAY_FIXTURE`, `TEST_SOLANA_REPLAY_MAX_BLOCKS`,
`TEST_SOLANA_TARGET_BLOCK_TIME` (default `200ms`, the slot target since the
reduction completed in October 2026; e.g. `400ms` for a fixture captured
before the stages),
`TEST_SOLANA_REPLAY_PRUNER`, `TEST_SOLANA_REPLAY_PRUNER_INTERVAL_SECONDS`,
`TEST_SOLANA_REPLAY_PRUNER_MAX_BLOCKS`, `TEST_SOLANA_REPLAY_SNAPSHOT`,
`TEST_SOLANA_REPLAY_SNAPSHOT_INTERVAL_SECONDS`,
`TEST_SOLANA_REPLAY_SNAPSHOT_BLOCKS_PER_FILE`
(same defaults as Ethereum), and boots from the shipped
`config/config_solana.yaml`. The endpoint hook points `solana.rpc_url` at the
mock and blanks the WS, key, and archive fields, so the replay fetches blind
(no slot hint gate) and the client carries the yaml's commitment, version
ceiling, and rewards flag. The verdict gates on the fixture's entries only,
every one of them a produced block: chain-skipped gap slots advance through
the production `ErrHeightSkipped` path without storing, so the wall clock,
timing samples, and correctness counts run over the entries, with the gaps
between them accepted as the chain's own skips.

The Bitcoin suite mirrors every knob with the `TEST_BITCOIN_*` prefix:
`TEST_BITCOIN_REPLAY_FIXTURE`, `TEST_BITCOIN_REPLAY_MAX_BLOCKS`,
`TEST_BITCOIN_TARGET_BLOCK_TIME` (default `10m`, Bitcoin mainnet's block
interval), `TEST_BITCOIN_REPLAY_PRUNER`, `TEST_BITCOIN_REPLAY_PRUNER_INTERVAL_SECONDS`,
`TEST_BITCOIN_REPLAY_PRUNER_MAX_BLOCKS`, `TEST_BITCOIN_REPLAY_SNAPSHOT`,
`TEST_BITCOIN_REPLAY_SNAPSHOT_INTERVAL_SECONDS`,
`TEST_BITCOIN_REPLAY_SNAPSHOT_BLOCKS_PER_FILE`
(same defaults as Ethereum), and boots from the shipped
`config/config_bitcoin.yaml`. Like `TEST_TRON_*`, the knobs deliberately live
outside the chain's config namespace: `BITCOIN_*` is reserved for the
connection vars the config loader reads, and the env scrub unsets every
`BITCOIN_*` var so a developer `.env` cannot leak into the measurement. The
endpoint hook points the bitcoin adapter at the mock and blanks the archive
endpoint and auth material; the replay client is built directly against the
mock with throwaway basic auth, so the loader's placeholder values never
reach the wire.

The loop runs through the generator's **`ConcurrentBlockProcessor`** — the real
production orchestration (worker pool, retry classification, in-order commit,
per-block `Committed block N` info logs). The worker count comes from the
shipped yaml's `concurrent_blocks` like production reads it; there is no replay
override knob, and the env scrub keeps stray `INDEXER_*` values out, so
raising concurrency is a yaml change exercised identically in production.

The run deliberately bypasses `blocks_per_minute` pacing (`0` disables the
processor's rate limiter) because it measures raw pipeline capacity against
the chain's BPS.

The config boots from the suite's shipped yaml (`config/config.yaml` for
Ethereum, `config/config_bsc.yaml` for BSC, `config/config_tron.yml` for
Tron, `config/config_bitcoin.yaml` for Bitcoin, `config/config_solana.yaml` for Solana), the same files production runs
(`block_poster_evm -config ...`), so chain
identity, batch sizes, badger caches, `prune_history: true` and the per-cycle
prune cap are production values, not bench approximations. Only what the
bench cannot take from it is overridden: the mock endpoint, the temp store and
snapshot dir, P2P off, no health server, open schema auth, a throwaway keyring,
and the forced-fast cadence below. Env overrides (`CHAIN_*`, `BITCOIN_*`,
`GETH_*`, `TRON_*`, `DEFRADB_*`, `INDEXER_*`, `PRUNER_*`, `SNAPSHOT_*`,
`SCHEMA_*`, `CONVERTER_*`, `LOGGER_*`, `SHINZOHUB_*` — what a developer `.env`
carries) are scrubbed for
the load, so the shipped yaml is the only input and the measurement reproduces.

The embedded DefraDB node (real badger on disk, loopback bind) runs with the
same node options the production bootstrap applies: the node identity comes
from a real file keyring under the store dir (throwaway secret, temp
directory) and is set via `SetNodeIdentity`, and badger gets its value-log
file size straight from the config — whatever the shipped yaml sets, the
bench and production both run with it.

The pruner and snapshotter run beside the replay loop with **forced-fast
defaults** — 10 s cycles, 50-block retention, 50-block snapshot files — so
delete and snapshot IO lands in the measurements the way production
background load does. The per-cycle prune size is the one pruner knob the
harness does not override: whatever the shipped yaml sets, the bench runs
with it, so raising it there concentrates the same deletes into fewer,
heavier cycles and moves this replay's average and tail. Their outcome
prints below the report box, one service per block: a summary line followed
by the operation timing (total / average / max, over cycles that actually
did work), and the block-count assertion is pruning-aware
(expected rows = processed − pruned).

### What this measures vs. live indexing

The loopback mock isolates the client-side pipeline, so the dominant
live-indexing cost is absent from the measurement: real RPC round-trips plus
the node's own work serving full blocks and receipts, and endpoint rate
limiting (a single 429 backoff can add seconds). A few smaller deltas remain
on the local side:

- **P2P off** — the production node runs the libp2p host and pubsub; the bench
  node does not.
- **Services forced-fast** — the pruner (10 s cycles, 50-block retention →
  real deletions mid-run) and snapshotter (10 s scans, 50-block files → real
  gzip writes) run beside the loop with their IO in the timings; only the
  health server stays off.
- **Fresh store** — the bench writes into a new badger; compaction and LSM
  shape change over months of production data.
- **Deployment** — production typically runs containerized with cgroup memory
  limits; the bench runs on the host.

**Write-collision concentration**: the loopback mock answers in near-zero
time and pacing is off, so concurrently processed blocks reach `Store` within the same
milliseconds, back to back — write pressure that paced production (real
fetch latency plus the `blocks_per_minute` dispatch floor) spreads over
minutes is compressed here into seconds. Under that pressure a block's
batch writes can exhaust their conflict retries and commit partially; the
block then lands unsigned and the signature-count verdict fails naming it.
Paced production stays below that pressure today — a red signature count
at several concurrently processed blocks is the deliberate stress finding, not a
harness bug.

So live per-block time ≈ acceptance average + (real RPC time − loopback time)
+ those residuals. This suite answers the
*"is the pipeline fast enough"* question, the live suite (`mise run evm-live-test`)
answers *"does it hold with the network in the loop"*.

## 3. The report

```
====================================================================================================
Blocks Replayed: 24001000 - 24001150   (151 blocks)
Concurrent Blocks: 1
Total Time:  24m9.6s
Target Throughput:  12s  / block
Effective Throughput:  9.6s / block
Headroom:    20.0%
Processing Budget (Network Latency, P2P, State Queries):  2.4s / block
____________________________________________________________________________________________________
Sequential Block Processing Stats:
 -  Average Block Time:  9.6431s
 -  Average Phase Times:  fetch 2.1ms || convert 41ms || store 9.6s
 -  Min: 7.852322104s || p50: 9.718181802s || p95: 11.342512257s || Max: 12.9185s
 - Outliers:
    - 24001082 - 12.918533708s - +34.0% vs avg
Pruner: 51 blocks / 53882 docs across 3 cycles
 - Pruning Duration: 4.2s total, 1.4s average, 2.1s max
Snapshots: 3
 - Snapshots Duration: 9.6s total, 3.2s average, 3.4s max
```

The report is bracketed by two `=` banners and splits inside: the throughput
section backs the verdict, the underscore divider opens the sequential block
processing stats. Every content line is space-padded to the 100-character
banner width (long lines are never truncated). The values above are
illustrative, not a real run; the `Pruner:`/`Snapshots:` blocks print below
the report, one two-line block per enabled service, and are skipped when a
service is disabled.

Two verdicts, both asserted:

1. **Throughput**: the effective per-block interval — wall clock from first
   dispatch to the last in-order commit, divided by the block count — must
   stay ≤ the target block interval. Missing it fails the test — the chain
   outruns the generator and the backlog grows forever. This — not per-block
   latency — is the gate, because contention inflates individual latencies
   even when the concurrent pipeline comfortably keeps up.
2. **Correctness**: read from the store itself, not from any service
   counter: the block collection must fill the whole range from the lowest
   stored block to the last with no gaps (stores are duplicate-rejecting,
   so a gap means a block silently failed or was pruned mid-range), and
   every stored block in that range must carry a `BlockSignature`
   (a signed block is a complete block, so a shortfall names a block that
   was committed with a partial store). The verdict does not consume the
   pruner's block counter: it is a deletion-event tally that can count one
   block under both of its prune strategies, so `processed - pruned` could
   contradict a healthy store; a counter disagreement with the store
   history is logged, not asserted.

The remaining statistics — `Average Block Time`, `Min`/`p50`/`p95`/`Max`,
`Outliers` — are per-block sums of the three phase durations: the time the
pipeline spent actually working each block. Reported as evidence, not gated.
Since fetch, convert, and store run in separate worker pools, a plain
fetch→commit window would mostly measure a block queuing between pools; the
phase sum ignores that idle time. Contention still shows up: the store phase
accumulates every attempt a block needed (processor-level retries re-enter
`Store`, and the batch-retry conflict sleeps live inside it), and at more
than one worker it includes the shared badger/`/seq/doc` write pressure.
Beyond-tip fetch dispatches that are still in flight when the run's last
block commits are cancelled and contribute no samples (they are also
excluded from the wall clock).

The two sections can disagree in either direction, and the direction is
the diagnostic. `Effective Throughput` is a wall-clock rate: with stores
serialized at one worker it settles on the store average, while the next
block's fetch and convert work hides inside each store's window.
`Average Block Time` counts that hidden work too, so it sits above the
effective interval by roughly the fetch + convert average (in the sample
above, 9.6431s against 9.6s). The reverse gap, an effective interval
above the phase sum, is the queuing shape the phase sum exists to exclude.

`Average Phase Times` decomposes the average block time into its
fetch / convert / store phases; the store share is the throughput ceiling
if stores are ever serialized — which is why the line exists.
