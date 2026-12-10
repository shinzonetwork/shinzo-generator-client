// Command fetch_blocks captures raw block data from a chain endpoint into a
// replay fixture for the replay acceptance suites. The --adapter flag picks
// the capture backend: the evm backend speaks transport-only JSON-RPC over
// HTTP (any EVM-compatible chain), the tron backend speaks the java-tron
// wallet API, and the bitcoin backend speaks Bitcoin Core's JSON-RPC 1.0
// dialect. The chain and network are plain parameters (--chain/--network):
// they only label the fixture and derive its filename.
//
// It stores the node's result bytes verbatim, so the replay mock server can
// serve exactly what the node served. Endpoint URLs and API keys are never
// written into the fixture.
//
// The GETH_* env var names are historical — the Generator is chain-agnostic,
// so this capture CLI reuses them like the rest of the tooling.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/utils"
)

const (
	// defaultBlockCount is how many blocks end at the tip when neither
	// --from nor --to is given.
	defaultBlockCount = 100

	// defaultDelay paces consecutive RPC requests to be polite to public
	// endpoints.
	defaultDelay = 250 * time.Millisecond

	// Retry bounds for transport errors, HTTP 429 and 5xx responses.
	maxRetries     = 5
	retryBaseDelay = 500 * time.Millisecond
	retryMaxDelay  = 8 * time.Second

	// httpTimeout bounds a single RPC round trip.
	httpTimeout = 30 * time.Second

	// Fixture output layout: fixtures for every chain share one directory
	// and the filename prefix identifies the chain
	// (e.g. ethereum_blocks_<from>_<to>.json).
	defaultOutDir = "replay/testdata"
	fixtureExt    = ".json"

	// fixturePartialSuffix marks an interrupted capture's fixture
	// (e.g. ethereum_blocks_100_120_partial.json) so consumers can tell a
	// mid-run snapshot from a complete capture.
	fixturePartialSuffix = "_partial"

	// Receipt capture modes recorded per block.
	receiptModeBatch = "batch"
	receiptModePerTx = "per-tx"

	// Capture adapters selectable via --adapter.
	adapterEVM     = "evm"
	adapterTron    = "tron"
	adapterBitcoin = "bitcoin"
	adapterSolana  = "solana"

	// maxErrorBodyBytes bounds how much of an error response body is
	// echoed into error messages.
	maxErrorBodyBytes = 1024

	// fixtureFilePerm is the fixture file's permission bits (owner-only:
	// the fixture contains chain data, but nothing should grow around it).
	fixtureFilePerm = 0o600
)

// rpcEnv bundles the endpoint connection parameters shared by every JSON-RPC
// request.
type rpcEnv struct {
	client     *http.Client
	url        string
	apiKey     string
	apiKeyType string
}

// captureOptions holds the parsed CLI parameters.
type captureOptions struct {
	adapter string
	chain   string
	network string
	from    uint64
	to      uint64
	out     string
	delay   time.Duration
}

// captureBackend abstracts the chain-family specifics of a capture: how the
// tip is resolved, how one block plus its receipts are fetched, and how the
// endpoint shows up in log lines. The evm backend speaks JSON-RPC (hex
// numbers, batch or per-tx receipts); the tron backend speaks the wallet API
// (decimal numbers, one per-block receipts call). The fixture envelope,
// retry pacing, interrupt handling, and atomic writes are shared.
type captureBackend interface {
	fetchTip(ctx context.Context) (uint64, error)
	captureBlock(ctx context.Context, num uint64) (*fixtureBlock, error)
	redactedEndpoint() string
}

// errBlockSkipped is the captureBackend contract's spelling for a height the
// chain never filled (a Solana leader skip): the backend answers the
// sentinel instead of an entry, the walk records nothing for it and moves
// on, so the fixture holds only produced blocks. A walk that hard-stopped
// on the first empty height could not produce fixtures on chains that skip.
var errBlockSkipped = errors.New("block skipped by the chain")

// newBackend resolves the --adapter flag into a capture backend, reading the
// adapter's endpoint env. The error names the env var the run is missing.
func newBackend(opts *captureOptions) (captureBackend, error) {
	switch opts.adapter {
	case adapterEVM:
		return newEVMBackend(opts)
	case adapterTron:
		return newTronBackend(opts)
	case adapterBitcoin:
		return newBitcoinBackend(opts)
	case adapterSolana:
		return newSolanaBackend(opts)
	default:
		return nil, fmt.Errorf("--adapter %q not supported (supported adapters: %s, %s, %s, %s)", opts.adapter, adapterEVM, adapterTron, adapterBitcoin, adapterSolana)
	}
}

// evmBackend captures over EVM-compatible JSON-RPC. The rpcEnv fields and
// the capture functions live unchanged in this file; the type only binds
// them to the captureBackend interface.
type evmBackend struct {
	env *rpcEnv
}

// newEVMBackend reads the EVM endpoint env. The GETH_* names are historical;
// any compatible JSON-RPC endpoint works.
func newEVMBackend(opts *captureOptions) (*evmBackend, error) {
	rpcURL := strings.TrimSpace(os.Getenv("GETH_RPC_URL"))
	if rpcURL == "" {
		return nil, fmt.Errorf("GETH_RPC_URL is required: point it at a JSON-RPC endpoint for %s %s", opts.chain, opts.network)
	}
	// The endpoint must be an ARCHIVAL node: fetching an arbitrary historical
	// block range needs full state/receipt history, which non-archival
	// (pruned/full) nodes serve only near the tip — deeper ranges return null
	// blocks or missing receipts and the capture fails partway through.
	// Endpoint and key are trimmed: a stray space on an .env line would
	// otherwise fail as an unparseable URL or a malformed header value.
	return &evmBackend{env: &rpcEnv{
		client:     &http.Client{Timeout: httpTimeout},
		url:        strings.TrimSpace(rpcURL),
		apiKey:     strings.TrimSpace(os.Getenv("GETH_API_KEY")),
		apiKeyType: os.Getenv("GETH_API_KEY_TYPE"),
	}}, nil
}

func (b *evmBackend) fetchTip(ctx context.Context) (uint64, error) {
	return fetchTip(ctx, b.env)
}

func (b *evmBackend) captureBlock(ctx context.Context, num uint64) (*fixtureBlock, error) {
	return captureBlock(ctx, b.env, num)
}

func (b *evmBackend) redactedEndpoint() string {
	return utils.RedactEndpoint(b.env.url)
}

// retryableError marks an RPC failure that a retry may fix. retryAfter
// carries the server's Retry-After hint when one was sent.
type retryableError struct {
	retryAfter time.Duration
	err        error
}

func (e *retryableError) Error() string {
	if e.retryAfter > 0 {
		return fmt.Sprintf("%v (Retry-After: %s)", e.err, e.retryAfter)
	}
	return e.err.Error()
}

func (e *retryableError) Unwrap() error { return e.err }

// retryBackoffFn is a test seam so unit tests can shrink the backoff waits.
var retryBackoffFn = retryBackoff //nolint:gochecknoglobals // test seam for retry timing

// retryBackoff grows exponentially from retryBaseDelay, capped at
// retryMaxDelay, so repeated failures never stall capture for minutes. The
// cap fires inside the loop: repeated unchecked doubling overflows the
// int64 duration to zero, which the final clamp would accept as-is.
func retryBackoff(attempt int) time.Duration {
	d := retryBaseDelay
	for range attempt {
		if d >= retryMaxDelay {
			return retryMaxDelay
		}
		d *= 2
	}
	if d > retryMaxDelay {
		d = retryMaxDelay
	}
	return d
}

// fixturePrefix builds the fixture filename prefix from the chain name, so
// fixtures for different chains coexist in the shared testdata directory.
func fixturePrefix(chain string) string {
	return strings.ToLower(chain) + "_blocks_"
}

// fixtureBlock holds one block's verbatim node responses. Receipts is always
// a JSON array of receipt objects regardless of capture mode (an empty array
// for the bitcoin capture, which has no receipt pass), so replay consumers
// treat every mode uniformly. Number's encoding is adapter-owned: the evm
// backend writes a hex quantity, the tron and bitcoin backends a decimal
// height; the on-disk envelope is identical and the chain label distinguishes
// them.
type fixtureBlock struct {
	Number      string          `json:"number"`       // evm: hex quantity, tron and bitcoin: decimal height
	Block       json.RawMessage `json:"block"`        // verbatim block body
	Receipts    json.RawMessage `json:"receipts"`     // receipt array, verbatim
	ReceiptMode string          `json:"receipt_mode"` // "batch", "per-tx", "block", or "none"
}

// fixtureMeta describes the capture. It intentionally carries no endpoint or
// key material.
type fixtureMeta struct {
	Chain          string `json:"chain"`
	Network        string `json:"network"`
	From           uint64 `json:"from"`
	To             uint64 `json:"to"`
	BlockCount     int    `json:"block_count"`
	CapturedAt     string `json:"captured_at"`
	CapturePartial bool   `json:"capture_partial,omitempty"`
}

// replayFixture is the on-disk format the replay acceptance suites
// replay through their mock JSON-RPC servers.
type replayFixture struct {
	Meta   fixtureMeta    `json:"meta"`
	Blocks []fixtureBlock `json:"blocks"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("fetch_blocks: %v", err)
	}
}

func run(args []string) error {
	// Load .env if present so the bare binary works outside a sourced
	// shell, matching config.LoadConfig's behavior.
	_ = godotenv.Load()

	opts, err := parseFlags(args)
	if err != nil {
		return err
	}

	backend, err := newBackend(opts)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tip, err := backend.fetchTip(ctx)
	if err != nil {
		return fmt.Errorf("resolve current tip: %w", err)
	}

	resolvedFrom, resolvedTo, err := resolveRange(opts.from, opts.to, tip)
	if err != nil {
		return err
	}
	//nolint:gosec // G706 false positive: the tainted labels are CR/LF-stripped
	// by sanitizeLogLabel, and the endpoint is reduced to scheme://host, but
	// this gosec build does not apply the rule's documented sanitizers
	// (strings.ReplaceAll, strconv.Quote) interprocedurally.
	log.Printf("capturing %s %s blocks %d..%d (tip %d) from %s",
		sanitizeLogLabel(opts.chain), sanitizeLogLabel(opts.network), resolvedFrom, resolvedTo, tip, backend.redactedEndpoint())

	return captureRange(ctx, backend, opts, resolvedFrom, resolvedTo)
}

// sanitizeLogLabel strips CR/LF from values that originate outside the
// program — flags and environment variables — so a hostile value cannot
// forge or spoof log lines.
func sanitizeLogLabel(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	return strings.ReplaceAll(s, "\r", "")
}

// parseFlags parses and validates the CLI flags.
func parseFlags(args []string) (*captureOptions, error) {
	opts := &captureOptions{}
	fs := flag.NewFlagSet("fetch_blocks", flag.ContinueOnError)
	// chain/network have no defaults: the fixture filename is derived from
	// --chain, so a silently prefilled chain would let a bare run of the
	// binary drop a fixture the acceptance suite's glob never finds.
	fs.StringVar(&opts.chain, "chain", "", "chain name labelling the fixture (required; e.g. BSC)")
	fs.StringVar(&opts.network, "network", "", "network name labelling the fixture (required; e.g. Mainnet)")
	fs.StringVar(&opts.adapter, "adapter", adapterEVM, fmt.Sprintf("capture backend (supported adapters: %s, %s, %s, %s)", adapterEVM, adapterTron, adapterBitcoin, adapterSolana))
	fs.Uint64Var(&opts.from, "from", 0, "first block to capture (0 = defaultBlockCount blocks ending at --to or the tip)")
	fs.Uint64Var(&opts.to, "to", 0, "last block to capture (0 = the current tip)")
	fs.StringVar(&opts.out, "out", "", fmt.Sprintf("output fixture path (default %s/<chain>_<from>_<to>%s)", defaultOutDir, fixtureExt))
	fs.DurationVar(&opts.delay, "delay", defaultDelay, "pause between RPC requests")
	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}

	// A blank chain or network would corrupt the fixture identity and its
	// filename, so reject it up front rather than mid-capture.
	if strings.TrimSpace(opts.chain) == "" {
		return nil, fmt.Errorf("--chain is required (it labels the fixture and derives its filename)")
	}
	if strings.TrimSpace(opts.network) == "" {
		return nil, fmt.Errorf("--network is required (it labels the fixture)")
	}
	// Fail before any endpoint is touched: an unknown adapter has no env to
	// read, and the error must list the supported values.
	switch opts.adapter {
	case adapterEVM, adapterTron, adapterBitcoin, adapterSolana:
	default:
		return nil, fmt.Errorf("--adapter %q not supported (supported adapters: %s, %s, %s, %s)", opts.adapter, adapterEVM, adapterTron, adapterBitcoin, adapterSolana)
	}
	return opts, nil
}

// resolveRange turns the raw --from/--to values into a concrete capture
// range. Zero values mean "unset": --to falls back to the current tip and
// --from then defaults to a defaultBlockCount window ending at --to.
func resolveRange(from, to, tip uint64) (uint64, uint64, error) {
	if to == 0 {
		to = tip
	}
	if to > tip {
		return 0, 0, fmt.Errorf("--to %d is beyond the current tip %d", to, tip)
	}
	if from == 0 {
		// uint64 subtraction wraps below genesis, so the window start is
		// derived from the count of blocks that actually exist: to+1 blocks
		// sit at or under --to, so a tipside defaultBlockCount window only
		// reaches back that far.
		from = to + 1 - min(to+1, defaultBlockCount)
	}
	if from > to {
		return 0, 0, fmt.Errorf("--from %d is greater than --to %d", from, to)
	}
	return from, to, nil
}

// fixtureOutPath derives the output path at save time instead of capture
// time: an interrupt rewrites the fixture's To to the last captured block,
// so a name built from the requested range would promise blocks the file
// does not contain, and the acceptance suite picks fixtures by mtime,
// replaying whatever the name claims. An explicit --out is used verbatim
// (the caller chose it); the default name uses the final range and marks
// partial captures with a _partial suffix.
func fixtureOutPath(opts *captureOptions, fx *replayFixture) string {
	if opts.out != "" {
		return opts.out
	}
	name := fmt.Sprintf("%s%d_%d%s", fixturePrefix(opts.chain), fx.Meta.From, fx.Meta.To, fixtureExt)
	if fx.Meta.CapturePartial {
		name = strings.TrimSuffix(name, fixtureExt) + fixturePartialSuffix + fixtureExt
	}
	return filepath.Join(defaultOutDir, name)
}

// captureRange walks the block range, fills the fixture and saves it. An
// interrupt (SIGINT/SIGTERM) stops capture and saves whatever was collected
// so far as a partial fixture instead of losing the work. A hard capture
// failure stops the walk the same way: the blocks before the failing one
// are valid capture work, so they are salvaged into a partial fixture and
// the error still surfaces to keep the run's exit non-zero. A backend may
// also answer a block with the errBlockSkipped sentinel, its spelling for
// a height the chain never filled; the walk records nothing for it and
// moves on, so the fixture holds only produced blocks.
func captureRange(ctx context.Context, backend captureBackend, opts *captureOptions, from, to uint64) error {
	fx := &replayFixture{
		Meta: fixtureMeta{
			Chain:      opts.chain,
			Network:    opts.network,
			From:       from,
			To:         to,
			CapturedAt: time.Now().UTC().Format(time.RFC3339),
		},
	}

	interrupted := false
	// failErr records a hard capture failure: the walk stops and the error
	// is re-raised after the salvage below, keeping the failure visible.
	var failErr error
	// lastCaptured feeds the partial fixture's To rewrite; it is only read
	// after the zero-block check, which guarantees at least one append ran.
	lastCaptured := from
	for num := from; num <= to && !interrupted && failErr == nil; num++ {
		fb, err := backend.captureBlock(ctx, num)
		if err != nil && !errors.Is(err, errBlockSkipped) {
			if ctx.Err() != nil {
				interrupted = true
				break
			}
			failErr = fmt.Errorf("block %d: %w", num, err)
			break
		}
		// The sentinel is the backend's way of reporting a height the chain
		// never filled: the fixture holds only produced blocks, so nothing
		// appends and lastCaptured keeps naming the last recorded block.
		// The slot still made RPC calls, so it is logged for visibility.
		if err != nil {
			log.Printf("block %d has no block on the chain, not recording an entry", num)
		} else {
			fx.Blocks = append(fx.Blocks, *fb)
			lastCaptured = num
			log.Printf("captured block %d (%d/%d, %s receipts)", num, num-from+1, to-from+1, fb.ReceiptMode)
		}

		// The pause paces the next request, so it must not run after the
		// final block: an interrupt landing in that last sleep would mark
		// a complete capture as partial.
		if num != to {
			if err := sleepCtx(ctx, opts.delay); err != nil {
				interrupted = true
			}
		}
	}

	// Zero blocks is not a fixture: a real block error re-raises as-is and
	// an interrupt reports its own reason, and neither writes a file, since
	// an empty _partial marker would be the newest file in testdata and
	// silently replace a complete capture in the suite's latest-file pick.
	// Nothing mid-capture was lost, so there is nothing to salvage.
	if len(fx.Blocks) == 0 {
		if failErr != nil {
			return failErr
		}
		return fmt.Errorf("interrupted before any block completed; no fixture written (requested %d..%d)", from, to)
	}
	if interrupted {
		// Runs with at least one block: a zero-block run returned above.
		// To is rewritten to the block actually captured last so the
		// fixture name never promises a range the file does not contain.
		fx.Meta.To = lastCaptured
		fx.Meta.CapturePartial = true
		log.Printf("interrupted - saving partial fixture (%d blocks)", len(fx.Blocks))
	} else if failErr != nil {
		// The failing block is the capture's natural end: rewriting To and
		// marking the fixture partial mirrors the interrupt salvage, and
		// the error is re-raised after the save so scripts still see it.
		fx.Meta.To = lastCaptured
		fx.Meta.CapturePartial = true
		log.Printf("capture failed, saving partial fixture (%d blocks)", len(fx.Blocks))
	}
	fx.Meta.BlockCount = len(fx.Blocks)

	out := fixtureOutPath(opts, fx)
	if err := saveFixture(fx, out); err != nil {
		return fmt.Errorf("save fixture: %w", err)
	}
	log.Printf("saved %d blocks to %s", len(fx.Blocks), out)
	if failErr != nil {
		return fmt.Errorf("%w (salvaged %d blocks to %s)", failErr, len(fx.Blocks), out)
	}
	return nil
}

// captureBlock fetches one block plus its receipts, keeping the node's result
// bytes verbatim.
func captureBlock(ctx context.Context, env *rpcEnv, num uint64) (*fixtureBlock, error) {
	hexNum := hexNum(num)

	blockRaw, err := rpcCall(ctx, env, "eth_getBlockByNumber", []any{hexNum, true})
	if err != nil {
		return nil, fmt.Errorf("eth_getBlockByNumber: %w", err)
	}
	if isJSONNull(blockRaw) {
		return nil, fmt.Errorf("block %s not available on the node (null result)", hexNum)
	}

	receipts, mode, err := captureReceipts(ctx, env, hexNum, blockRaw)
	if err != nil {
		return nil, err
	}

	return &fixtureBlock{Number: hexNum, Block: blockRaw, Receipts: receipts, ReceiptMode: mode}, nil
}

// captureReceipts prefers the batch eth_getBlockReceipts call and falls back
// to per-transaction eth_getTransactionReceipt when the batch answer is
// unavailable — a transport/envelope error, a null result (pruned or
// non-archival nodes), or a receipt count that disagrees with the block's
// transaction count — mirroring the production fetcher's fallback. Serving
// null or partial receipts to the replay would time a block without its
// receipt work and flatter the benchmark.
func captureReceipts(ctx context.Context, env *rpcEnv, hexNum string, blockRaw json.RawMessage) (json.RawMessage, string, error) {
	var block struct {
		Transactions []struct {
			Hash string `json:"hash"`
		} `json:"transactions"`
	}
	if err := json.Unmarshal(blockRaw, &block); err != nil {
		return nil, "", fmt.Errorf("parse block transactions: %w", err)
	}

	receipts, err := rpcCall(ctx, env, "eth_getBlockReceipts", []any{hexNum})
	switch {
	case err == nil && !isJSONNull(receipts):
		var batch []json.RawMessage
		if jerr := json.Unmarshal(receipts, &batch); jerr == nil && len(batch) == len(block.Transactions) {
			return receipts, receiptModeBatch, nil
		}
		log.Printf("block %s: eth_getBlockReceipts returned %d receipts for %d transactions, falling back to per-tx receipts", hexNum, len(batch), len(block.Transactions))
	case err != nil:
		log.Printf("block %s: eth_getBlockReceipts unavailable, falling back to per-tx receipts: %v", hexNum, err)
	default:
		log.Printf("block %s: eth_getBlockReceipts returned null (pruned or non-archival node), falling back to per-tx receipts", hexNum)
	}

	perTx := make([]json.RawMessage, 0, len(block.Transactions))
	for _, tx := range block.Transactions {
		raw, err := rpcCall(ctx, env, "eth_getTransactionReceipt", []any{tx.Hash})
		if err != nil {
			return nil, "", fmt.Errorf("eth_getTransactionReceipt %s: %w", tx.Hash, err)
		}
		if isJSONNull(raw) {
			return nil, "", fmt.Errorf("receipt for tx %s not found", tx.Hash)
		}
		perTx = append(perTx, raw)
	}
	joined, err := json.Marshal(perTx)
	if err != nil {
		return nil, "", fmt.Errorf("join per-tx receipts: %w", err)
	}
	return joined, receiptModePerTx, nil
}

// fetchTip resolves the node's current tip via eth_blockNumber.
func fetchTip(ctx context.Context, env *rpcEnv) (uint64, error) {
	raw, err := rpcCall(ctx, env, "eth_blockNumber", []any{})
	if err != nil {
		return 0, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return 0, fmt.Errorf("parse eth_blockNumber result: %w", err)
	}
	tip, err := parseHexUint(hexStr)
	if err != nil {
		return 0, fmt.Errorf("parse eth_blockNumber result %q: %w", hexStr, err)
	}
	return tip, nil
}

// withRetries wraps one request attempt in the shared retry loop: transport
// errors and HTTP 429/5xx responses retry with Retry-After or exponential
// backoff; anything else is the endpoint's answer and returns immediately
// for the caller to interpret. Both capture backends (the EVM JSON-RPC
// transport and the Tron wallet API) share it; each supplies its own once
// function carrying its request shape and error wrapping.
func withRetries(ctx context.Context, method string, once func() (json.RawMessage, error)) (json.RawMessage, error) {
	var lastErr error
	for attempt := range maxRetries {
		if attempt > 0 {
			wait := retryBackoffFn(attempt)
			var rerr *retryableError
			if errors.As(lastErr, &rerr) && rerr.retryAfter > 0 {
				wait = rerr.retryAfter
			}
			if err := sleepCtx(ctx, wait); err != nil {
				return nil, err
			}
		}

		result, err := once()
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !isRetryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s: giving up after %d attempts: %w", method, maxRetries, lastErr)
}

// rpcCall performs one JSON-RPC request, retrying transport errors and HTTP
// 429/5xx responses with Retry-After or exponential backoff. JSON-RPC
// envelope errors are not retried: they are the node's answer (e.g. a missing
// eth_getBlockReceipts method) and the caller decides what to do with them.
func rpcCall(ctx context.Context, env *rpcEnv, method string, params any) (json.RawMessage, error) {
	return withRetries(ctx, method, func() (json.RawMessage, error) {
		return rpcOnce(ctx, env, method, params)
	})
}

// rpcOnce issues a single JSON-RPC request and returns the raw result bytes.
func rpcOnce(ctx context.Context, env *rpcEnv, method string, params any) (json.RawMessage, error) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.url, bytes.NewReader(payload))
	if err != nil {
		// url.Parse's error echoes the raw URL, which can carry credential
		// material (Solana gateways commonly take the key as a query
		// parameter), so it is redacted before the error leaves here.
		return nil, fmt.Errorf("build request: %w", utils.RedactHTTPError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	// Both key and header name are required: setting a header with an empty
	// name is a protocol error, and a key without a name is unusable anyway.
	// The header name is trimmed and lower-cased here so a stray space on an
	// .env value cannot reach the transport, which rejects an invalid header
	// field name only after every retry attempt has burned.
	if env.apiKey != "" && env.apiKeyType != "" {
		req.Header.Set(strings.ToLower(strings.TrimSpace(env.apiKeyType)), env.apiKey)
	}

	resp, err := env.client.Do(req)
	if err != nil {
		// net/http's client wraps every failed request in a *url.Error whose
		// Error() echoes the full request URL. The endpoint can carry
		// credential material in its query, and these errors surface in the
		// capture's retry and failure logs, so the URL is reduced to
		// scheme://host before the error leaves the transport.
		return nil, &retryableError{err: utils.RedactHTTPError(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, &retryableError{
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			err:        fmt.Errorf("http status %d from %s", resp.StatusCode, utils.RedactEndpoint(env.url)),
		}
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, fmt.Errorf("http status %d from %s: %s", resp.StatusCode, utils.RedactEndpoint(env.url), string(body))
	}

	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode rpc response: %w", err)
	}
	if envelope.Error != nil {
		return nil, &rpcEnvelopeError{code: envelope.Error.Code, message: envelope.Error.Message}
	}
	return envelope.Result, nil
}

// rpcEnvelopeError is a JSON-RPC envelope error the node answered: the code
// is the node's business answer, not a transport failure, so it is never
// retried (withRetries only retries retryableError values). Its message is
// byte-identical to the plain formatting it replaces, so the EVM and Tron
// paths behave unchanged; the typed code exists so the solana backend can
// classify missing-slot outcomes without parsing error strings.
type rpcEnvelopeError struct {
	code    int
	message string
}

func (e *rpcEnvelopeError) Error() string {
	return fmt.Sprintf("rpc error %d: %s", e.code, e.message)
}

// isRetryable reports whether the error is worth another attempt.
func isRetryable(err error) bool {
	var rerr *retryableError
	return errors.As(err, &rerr)
}

// parseRetryAfter parses a numeric Retry-After header, clamping negative or
// absurd values to a sane window.
func parseRetryAfter(raw string) time.Duration {
	if raw == "" {
		return 0
	}
	secs, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs) * time.Second
	if d > retryMaxDelay {
		return retryMaxDelay
	}
	return d
}

// saveFixture writes the fixture atomically: full bytes to a temp file, then
// a rename, so a crash never leaves a truncated fixture behind.
func saveFixture(fx *replayFixture, out string) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil { //nolint:mnd
		return fmt.Errorf("create output dir: %w", err)
	}
	data, err := json.MarshalIndent(fx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal fixture: %w", err)
	}
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, data, fixtureFilePerm); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	return os.Rename(tmp, out)
}

// sleepCtx sleeps for d, aborting early when the context is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// hexNum formats a block number the way nodes expect it in params.
func hexNum(num uint64) string {
	return "0x" + strconv.FormatUint(num, 16)
}

// parseHexUint parses a hex-quantity string ("0x...") into a uint64.
func parseHexUint(s string) (uint64, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(s), "0x")
	if trimmed == "" {
		return 0, fmt.Errorf("empty hex quantity")
	}
	n, err := strconv.ParseUint(trimmed, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("parse hex quantity %q: %w", s, err)
	}
	return n, nil
}

// isJSONNull reports whether raw is a JSON null (e.g. an unknown block).
func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
