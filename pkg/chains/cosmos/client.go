package cosmos

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxResponseBytes bounds a single CometBFT/REST response body. Blocks with
// large IBC client updates stay well below it.
const maxResponseBytes = 64 << 20

// errorBodyPreviewBytes bounds how much of a failed response body is quoted
// in the returned error.
const errorBodyPreviewBytes = 200

// ErrHeightNotYetAvailable marks a height the REST or CometBFT node has not
// reached yet, though the EVM side already serves it. Its text keeps the
// "not found" convention of pkg/errors.IsErrNotFound, so the processor waits
// for the height as it does for an EVM height not produced yet instead of
// dropping it after the ordinary retries.
var ErrHeightNotYetAvailable = errors.New("height not found yet")

// notYetAvailableMarkers are the answers (HTTP 500) of a node that is behind
// the requested height. A pruned height ("height N is not available, lowest
// height is M") is deliberately absent: waiting never clears it.
var notYetAvailableMarkers = []string{ //nolint:gochecknoglobals // read-only match table
	// Cosmos REST: "invalid height: requested height N but height must not
	// be less than 1 or greater than the current height N-1".
	"greater than the current height",
	// CometBFT: "height N must be less than or equal to the current
	// blockchain height N-1".
	"must be less than or equal to the current blockchain height",
}

// resultsMissingMarker is CometBFT's block_results answer for a height whose
// results it does not hold: either not saved yet or already pruned. The text
// is the same for both, so the node's latest height has to tell them apart.
const resultsMissingMarker = "could not find results for height"

// errResultsMissing marks a resultsMissingMarker answer until
// classifyMissingResults decides what it means. Its text must not match
// pkg/errors.IsErrNotFound, or a pruned height would be waited for forever.
var errResultsMissing = errors.New("block results unavailable")

// latestHeightTTL is how long the CometBFT node's latest height is reused, so
// that waiting on a height does not add a /status call to every retry. A stale
// value is only ever too low, which means waiting a little longer.
const latestHeightTTL = 5 * time.Second

// heightNotYetAvailable reports whether a node answer says the requested
// height is above its current height.
func heightNotYetAvailable(answer string) bool {
	for _, marker := range notYetAvailableMarkers {
		if strings.Contains(answer, marker) {
			return true
		}
	}
	return false
}

// Client reads the native Cosmos view of a block from a CometBFT RPC
// endpoint (/block_results: execution results and events) and the Cosmos
// REST API (GetBlockWithTxs: tx bytes and JSON-decoded messages). Decoding
// via REST keeps the generator free of the chain's protobuf registry.
type Client struct {
	rpcURL string
	lcdURL string
	http   *http.Client
	// chainID is the Cosmos chain ID both endpoints must serve. Connect
	// checks it, and every REST block must carry it.
	chainID string

	latestMu     sync.Mutex
	latestHeight int64 // CometBFT node's latest height as of latestAt
	latestAt     time.Time
}

// NewClient creates a Client for the chain chainID. A positive timeout
// bounds each request.
func NewClient(rpcURL, lcdURL, chainID string, timeout time.Duration) *Client {
	httpClient := &http.Client{}
	if timeout > 0 {
		httpClient.Timeout = timeout
	}
	return &Client{
		rpcURL:  strings.TrimRight(rpcURL, "/"),
		lcdURL:  strings.TrimRight(lcdURL, "/"),
		http:    httpClient,
		chainID: chainID,
	}
}

// Connect checks that the CometBFT and REST endpoints both serve the
// configured chain: the node's network from /status and the chain ID of the
// latest REST block must equal it. /block_results carries no block hash, so
// for an empty block nothing else would catch an rpc_url that points at
// another network.
func (c *Client) Connect(ctx context.Context) error {
	if c.chainID == "" {
		return fmt.Errorf("cosmos connect: no chain ID configured") //nolint:err113
	}
	var status rpcResponse[nodeStatus]
	if err := c.getJSON(ctx, c.rpcURL+"/status", &status); err != nil {
		return fmt.Errorf("cosmos connect: CometBFT status: %w", err)
	}
	if status.Result == nil || status.Result.NodeInfo.Network != c.chainID {
		var network string
		if status.Result != nil {
			network = status.Result.NodeInfo.Network
		}
		return fmt.Errorf("cosmos connect: CometBFT serves network %q, want %q (cosmos.chain_id)", network, c.chainID) //nolint:err113
	}
	var latest lcdLatestBlock
	if err := c.getJSON(ctx, c.lcdURL+"/cosmos/base/tendermint/v1beta1/blocks/latest", &latest); err != nil {
		return fmt.Errorf("cosmos connect: REST latest block: %w", err)
	}
	if latest.Block.Header.ChainID != c.chainID {
		return fmt.Errorf("cosmos connect: REST serves chain %q, want %q (cosmos.chain_id)", latest.Block.Header.ChainID, c.chainID) //nolint:err113
	}
	return nil
}

// FetchBlock fetches and assembles the Cosmos view of the block at height.
// Both requests run concurrently; the tx counts of the two sources must agree.
func (c *Client) FetchBlock(ctx context.Context, height int64) (*Block, error) {
	var (
		wg             sync.WaitGroup
		lcd            lcdBlockWithTxs
		results        *blockResults
		lcdErr, rpcErr error
	)
	wg.Add(2) //nolint:mnd // two concurrent requests
	go func() {
		defer wg.Done()
		lcdErr = c.getJSON(ctx, fmt.Sprintf("%s/cosmos/tx/v1beta1/txs/block/%d?pagination.limit=10000", c.lcdURL, height), &lcd)
	}()
	go func() {
		defer wg.Done()
		var resp rpcResponse[blockResults]
		rpcErr = c.getJSON(ctx, fmt.Sprintf("%s/block_results?height=%d", c.rpcURL, height), &resp)
		if rpcErr == nil {
			switch {
			case resp.Error != nil && heightNotYetAvailable(resp.Error.Data):
				rpcErr = fmt.Errorf("block_results: %w: %s", ErrHeightNotYetAvailable, resp.Error.Data)
			case resp.Error != nil && strings.Contains(resp.Error.Data, resultsMissingMarker):
				rpcErr = fmt.Errorf("block_results: %w: %s", errResultsMissing, resp.Error.Data)
			case resp.Error != nil:
				rpcErr = fmt.Errorf("block_results: %s: %s", resp.Error.Message, resp.Error.Data) //nolint:err113
			case resp.Result == nil:
				rpcErr = fmt.Errorf("block_results: empty result") //nolint:err113
			default:
				results = resp.Result
			}
		}
		if errors.Is(rpcErr, errResultsMissing) {
			rpcErr = c.classifyMissingResults(ctx, height, rpcErr)
		}
	}()
	wg.Wait()
	// A CometBFT node that is behind outranks any REST failure: the height is
	// worth waiting for, and a lasting REST failure surfaces once it is reached.
	if errors.Is(rpcErr, ErrHeightNotYetAvailable) {
		return nil, fmt.Errorf("cosmos block %d: %w", height, rpcErr)
	}
	if lcdErr != nil {
		return nil, fmt.Errorf("cosmos block %d: %w", height, lcdErr)
	}
	if rpcErr != nil {
		return nil, fmt.Errorf("cosmos block %d: %w", height, rpcErr)
	}
	if c.chainID != "" && lcd.Block.Header.ChainID != c.chainID {
		return nil, fmt.Errorf("cosmos block %d: REST returned chain %q, want %q", height, lcd.Block.Header.ChainID, c.chainID) //nolint:err113
	}
	return assembleBlock(height, &lcd, results)
}

// classifyMissingResults turns missing block results into
// ErrHeightNotYetAvailable when the node is at or below height, and into an
// ordinary error when it is past it: those results were pruned (or skipped by
// a state sync) and waiting never brings them back. The node saves a block
// before its results, so its latest height can itself still lack results.
func (c *Client) classifyMissingResults(ctx context.Context, height int64, missing error) error {
	latest, err := c.latestCometHeight(ctx)
	if err != nil {
		return fmt.Errorf("%w; cannot tell whether they are pruned: %w", missing, err)
	}
	if height >= latest {
		return fmt.Errorf("%w: CometBFT node is at height %d: %w", ErrHeightNotYetAvailable, latest, missing)
	}
	return fmt.Errorf("results pruned: CometBFT node is at height %d: %w", latest, missing)
}

// latestCometHeight returns the CometBFT node's latest height, at most
// latestHeightTTL old.
func (c *Client) latestCometHeight(ctx context.Context) (int64, error) {
	c.latestMu.Lock()
	latest, at := c.latestHeight, c.latestAt
	c.latestMu.Unlock()
	if !at.IsZero() && time.Since(at) < latestHeightTTL {
		return latest, nil
	}

	var status rpcResponse[nodeStatus]
	if err := c.getJSON(ctx, c.rpcURL+"/status", &status); err != nil {
		return 0, fmt.Errorf("CometBFT status: %w", err)
	}
	if status.Result == nil {
		return 0, fmt.Errorf("CometBFT status: empty result") //nolint:err113
	}
	latest, err := strconv.ParseInt(status.Result.SyncInfo.LatestBlockHeight, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("CometBFT status: latest height: %w", err)
	}

	c.latestMu.Lock()
	c.latestHeight, c.latestAt = latest, time.Now()
	c.latestMu.Unlock()
	return latest, nil
}

// getJSON GETs url and decodes the JSON body into out.
func (c *Client) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		// Matched on the whole body: the quoted preview may cut the marker off.
		if heightNotYetAvailable(string(body)) {
			return fmt.Errorf("GET %s: %w: %s", req.URL.Path, ErrHeightNotYetAvailable, truncate(string(body), errorBodyPreviewBytes))
		}
		if strings.Contains(string(body), resultsMissingMarker) {
			return fmt.Errorf("GET %s: %w: %s", req.URL.Path, errResultsMissing, truncate(string(body), errorBodyPreviewBytes))
		}
		return fmt.Errorf("GET %s: status %d: %s", req.URL.Path, resp.StatusCode, truncate(string(body), errorBodyPreviewBytes)) //nolint:err113
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("GET %s: decode: %w", req.URL.Path, err)
	}
	return nil
}

// assembleBlock joins the REST and CometBFT views of one block. Transactions
// are matched by position, which both sources report in block order.
func assembleBlock(height int64, lcd *lcdBlockWithTxs, results *blockResults) (*Block, error) {
	if h, err := strconv.ParseInt(lcd.Block.Header.Height, 10, 64); err != nil || h != height {
		return nil, fmt.Errorf("cosmos block %d: REST returned height %q", height, lcd.Block.Header.Height) //nolint:err113
	}
	if h, err := strconv.ParseInt(results.Height, 10, 64); err != nil || h != height {
		return nil, fmt.Errorf("cosmos block %d: block_results returned height %q", height, results.Height) //nolint:err113
	}
	if lcd.Pagination != nil && lcd.Pagination.NextKey != nil && *lcd.Pagination.NextKey != "" {
		return nil, fmt.Errorf("cosmos block %d: REST tx list is paginated", height) //nolint:err113
	}
	rawTxs := lcd.Block.Data.Txs
	if len(lcd.Txs) != len(rawTxs) || len(results.TxsResults) != len(rawTxs) {
		return nil, fmt.Errorf("cosmos block %d: tx count mismatch: %d tx bytes, %d decoded txs, %d results", //nolint:err113
			height, len(rawTxs), len(lcd.Txs), len(results.TxsResults))
	}

	hashBytes, err := base64.StdEncoding.DecodeString(lcd.BlockID.Hash)
	if err != nil {
		return nil, fmt.Errorf("cosmos block %d: decode block hash: %w", height, err)
	}

	block := &Block{
		Height:         height,
		Hash:           "0x" + hex.EncodeToString(hashBytes),
		Transactions:   make([]Transaction, len(rawTxs)),
		FinalizeEvents: convertEvents(results.FinalizeBlockEvents),
		BeginEvents:    convertEvents(results.BeginBlockEvents),
		EndEvents:      convertEvents(results.EndBlockEvents),
	}
	for i, rawTx := range rawTxs {
		txBytes, err := base64.StdEncoding.DecodeString(rawTx)
		if err != nil {
			return nil, fmt.Errorf("cosmos block %d: decode tx %d: %w", height, i, err)
		}
		sum := sha256.Sum256(txBytes)
		result := results.TxsResults[i]
		decoded := lcd.Txs[i]

		messages := make([]Message, len(decoded.Body.Messages))
		for j, msg := range decoded.Body.Messages {
			var probe struct {
				Type string `json:"@type"`
			}
			if err := json.Unmarshal(msg, &probe); err != nil {
				return nil, fmt.Errorf("cosmos block %d: tx %d message %d: %w", height, i, j, err)
			}
			messages[j] = Message{Index: j, TypeURL: probe.Type, Body: string(msg)}
		}

		block.Transactions[i] = Transaction{
			Hash:      strings.ToUpper(hex.EncodeToString(sum[:])),
			Index:     i,
			Code:      result.Code,
			Codespace: result.Codespace,
			GasWanted: result.GasWanted,
			GasUsed:   result.GasUsed,
			Memo:      decoded.Body.Memo,
			Fee:       string(decoded.AuthInfo.Fee),
			Messages:  messages,
			Events:    convertEvents(result.Events),
		}
	}
	return block, nil
}

// convertEvents keeps each event's attributes as a JSON array of their keys
// and values.
func convertEvents(events []abciEvent) []Event {
	out := make([]Event, len(events))
	for i, ev := range events {
		attributes := ev.Attributes
		if attributes == nil {
			attributes = []eventAttribute{}
		}
		attrs, _ := json.Marshal(attributes) // marshaling strings cannot fail
		out[i] = Event{Index: i, Type: ev.Type, Attributes: string(attrs)}
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
