package solana

import (
	"cmp"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/errors"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/utils"

	solana "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

// Solana JSON-RPC server error codes that classify a missing-block outcome.
// A missing slot surfaces both as a null result and as dedicated error codes
// depending on where the node looked, so every variant must be mapped.
const (
	// rpcCodeBlockCleanedUp: the block existed but was pruned below the
	// node's ledger floor (full nodes keep only recent history).
	rpcCodeBlockCleanedUp = -32001
	// rpcCodeBlockNotAvailable: the slot is not in the node's blockstore,
	// typical for slots that are not yet processed or were skipped.
	rpcCodeBlockNotAvailable = -32004
	// rpcCodeSlotSkipped: the slot was skipped by its leader or lost in a
	// ledger jump to a recent snapshot.
	rpcCodeSlotSkipped = -32007
	// rpcCodeLongTermStorageSlotSkipped: the slot is absent from the node's
	// long-term storage (e.g. BigTable).
	rpcCodeLongTermStorageSlotSkipped = -32009
	// rpcCodeBlockStatusNotAvailable: the slot is final, and the node has not
	// finished writing its transactions' statuses.
	rpcCodeBlockStatusNotAvailable = -32014
	// rpcCodeUnsupportedTransactionVersion: the block contains versioned
	// transactions but maxSupportedTransactionVersion was absent or too low.
	// Unreachable in production because the client always sends the parameter.
	rpcCodeUnsupportedTransactionVersion = -32015
	// rpcCodeMinContextSlotNotReached: the node's newest slot at the call's
	// commitment is below the call's minContextSlot.
	rpcCodeMinContextSlotNotReached = -32016
	// jsonRPCMethodNotFound is the JSON-RPC standard error code pair with
	// method_missing diagnostics: a node without a method (e.g. an archive
	// node proxy without getFirstAvailableBlock) is diagnosable as such.
	jsonRPCMethodNotFound = -32601
)

// Sentinel errors returned by Client so the fetcher can apply policy
// (tip comparison, archive routing) without parsing library error strings.
// None of these messages contain "not found": that substring belongs to the
// transient block-pending condition and drives the processor's infinite
// retry loop, which permanently-missing blocks must never trigger.
var (
	errNotConfirmed         = stderrors.New("block not confirmed at the requested commitment")
	errSlotSkipped          = stderrors.New("slot skipped or missing from node storage")
	errBlockNotAvailable    = stderrors.New("block not available on node")
	errBlockStatusPending   = stderrors.New("block's transaction statuses not written yet")
	errBlockCleanedUp       = stderrors.New("block cleaned up from node ledger")
	errArchiveNotConfigured = stderrors.New("archive RPC endpoint not configured")
	errNoNextBlock          = stderrors.New("no block above the slot at the requested commitment yet")
	errMinContextSlot       = stderrors.New("node has not reached the read's minimum slot")
	errSlotsDiffer          = stderrors.New("node answered the calls of a batch at different slots")
)

// httpStatusSampleLimit bounds the body sample carried by httpStatusError:
// a provider error page must not dump megabytes into the log line.
const httpStatusSampleLimit = 200

// tcpKeepAliveInterval is the interval between TCP keep-alive probes on
// pooled connections to the RPC endpoints: long-lived idle connections must
// survive NAT timeouts and notice a half-open peer without per-request
// dialing.
const tcpKeepAliveInterval = 30 * time.Second

// ClientOptions carries the dial-time parameters for Client.
type ClientOptions struct {
	// RPCURL is the main JSON-RPC endpoint. Required.
	RPCURL string
	// ArchiveRPCURL optionally points at an archive node for slots below the
	// main endpoint's ledger floor. Empty disables archive routing.
	ArchiveRPCURL string
	// Commitment bounds block visibility; only "confirmed" and "finalized"
	// are valid (validated by the config layer).
	Commitment string
	// MaxSupportedTransactionVersion is mandatory on getBlock calls: blocks
	// containing versioned transactions error out without it.
	MaxSupportedTransactionVersion uint64
	// Rewards controls whether the block rewards array is fetched.
	Rewards bool
	// APIKey / APIKeyType add a static header to every request for
	// header-authenticated RPC providers. Empty key = no header.
	APIKey     string
	APIKeyType string
	// DialTimeoutSeconds bounds the per-phase connection setup (TCP dial,
	// TLS handshake, time to the first response byte). 0 or negative falls
	// back to config.DefaultSolanaDialTimeoutSeconds. There is deliberately
	// no whole-request timeout: a full-fidelity hot-slot body streams for
	// unbounded time after the first byte, so only the connection phases
	// are bounded.
	DialTimeoutSeconds int
}

// Client wraps the JSON-RPC transport for Solana nodes and converts
// responses into the package's local types, keeping solana-go SDK types at
// the call boundary. It is a read-only client, so every RPC it issues is
// safe to re-issue by the processor's retry policy, and it is safe for
// concurrent use across slots. There is no retry or backoff inside the
// client: those live in the shared block processor.
type Client struct {
	client        *rpc.Client
	archiveClient *rpc.Client

	commitment   rpc.CommitmentType
	maxTxVersion *uint64
	rewards      bool
	rpcErrors    metric.Int64Counter
}

// NewClient builds the HTTP transport (per-phase dial timeouts, optional
// API-key header) and the block client. No network I/O happens here: the
// HTTP layer dials lazily, so callers perform one cheap RPC (the fetcher's
// connect health check) to fail fast on a bad endpoint or key.
func NewClient(ctx context.Context, opts ClientOptions) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.NewRPCConnectionFailed("solana", "NewClient", "all endpoints",
			fmt.Errorf("construction context cancelled before connecting: %w", err))
	}
	if opts.RPCURL == "" {
		return nil, errors.NewConfigurationError("solana", "NewClient",
			"solana rpc_url is empty; set SOLANA_RPC_URL or the config rpc_url", "", nil)
	}

	rpcErrors, meterErr := otel.Meter("github.com/shinzonetwork/shinzo-generator-client/pkg/chains/solana").Int64Counter("shinzo.generator.rpc.errors",
		metric.WithDescription("Failed Solana JSON-RPC calls, by rpc.method and error.type. Not-yet-produced and skipped slots are not counted."),
		metric.WithUnit("{error}"),
	)
	if meterErr != nil {
		otel.Handle(meterErr)
	}

	c := &Client{
		commitment:   rpc.CommitmentType(opts.Commitment),
		maxTxVersion: &opts.MaxSupportedTransactionVersion,
		rewards:      opts.Rewards,
		rpcErrors:    rpcErrors,
	}

	c.client = rpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts(opts.RPCURL, rpcClientOpts(opts)))

	if opts.ArchiveRPCURL != "" {
		c.archiveClient = rpc.NewWithCustomRPCClient(jsonrpc.NewClientWithOpts(opts.ArchiveRPCURL, rpcClientOpts(opts)))
	}

	return c, nil
}

// rpcClientOpts builds the jsonrpc options for one endpoint: a dial-timeout
// HTTP transport plus the optional API-key header. A separate transport per
// endpoint keeps idle-connection pools isolated.
func rpcClientOpts(opts ClientOptions) *jsonrpc.RPCClientOpts {
	return &jsonrpc.RPCClientOpts{
		HTTPClient:   &http.Client{Transport: newHTTPTransport(opts.DialTimeoutSeconds)},
		CustomHeader: authHeader(opts.APIKey, opts.APIKeyType),
	}
}

// authHeader builds the static header for header-authenticated providers.
// An empty key yields no header; an empty type falls back to the customary
// x-api-key (matching the EVM adapter's api_key/api_key_type handling).
func authHeader(apiKey, apiKeyType string) http.Header {
	if apiKey == "" {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(apiKeyType))
	if name == "" {
		name = "x-api-key"
	}
	return http.Header{name: []string{apiKey}}
}

// newHTTPTransport wraps the default-like transport with per-phase dial
// budgets: TCP dial, TLS handshake, and time to the first response byte
// share the configured dial timeout. The body itself streams without a
// budget: a full-fidelity hot-slot response can legitimately take longer to
// transfer than its time-to-first-byte, and a whole-request timeout would
// kill the read mid-body.
func newHTTPTransport(dialTimeoutSeconds int) http.RoundTripper {
	if dialTimeoutSeconds <= 0 {
		dialTimeoutSeconds = config.DefaultSolanaDialTimeoutSeconds
	}
	timeout := time.Duration(dialTimeoutSeconds) * time.Second
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: tcpKeepAliveInterval,
	}
	return &httpStatusTransport{
		base: &http.Transport{
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
		},
	}
}

// httpStatusTransport turns non-2xx HTTP responses into typed errors. Solana
// providers return rate-limit (429) and auth failures at the HTTP layer,
// while JSON-RPC-level errors ride 200 envelopes, so the two layers can be
// classified distinctly (the same shape Tron adopted).
type httpStatusTransport struct {
	base http.RoundTripper
}

func (t *httpStatusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}

	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
		sample := readBodySample(resp)
		return nil, &httpStatusError{
			status: resp.StatusCode,
			msg:    sample,
		}
	}
	return resp, nil
}

// httpStatusError is a non-2xx provider status with a capped body sample.
// Its message carries no URL, so it is safe to log verbatim.
type httpStatusError struct {
	status int
	msg    string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("http status %d: %s", e.status, e.msg)
}

// readBodySample reads at most httpStatusSampleLimit bytes and closes the
// body, so a failed response never keeps a pooled connection.
func readBodySample(resp *http.Response) string {
	if resp.Body == nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, httpStatusSampleLimit))
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return string(raw)
}

// GetBlock fetches a slot with full fidelity: complete transactions with
// metadata (including inner instructions and token balances), and rewards
// per configuration. Transport-level outcomes are mapped to package
// sentinels so the fetcher can classify skip vs transient without touching
// library error strings.
func (c *Client) GetBlock(ctx context.Context, slot uint64) (*Block, error) {
	out, err := c.getBlock(ctx, slot, c.client)
	c.countRPCError(ctx, "getBlock", err)
	if err != nil {
		return nil, err
	}
	return c.convertBlock(out, slot)
}

// GetBlockFromArchive fetches a slot from the archive endpoint, used when
// the main endpoint reports the block pruned below its ledger floor. Fails
// with errArchiveNotConfigured when no archive endpoint is configured (no
// RPC is issued).
func (c *Client) GetBlockFromArchive(ctx context.Context, slot uint64) (*Block, error) {
	if c.archiveClient == nil {
		return nil, errArchiveNotConfigured
	}
	out, err := c.getBlock(ctx, slot, c.archiveClient)
	c.countRPCError(ctx, "getBlockFromArchive", err)
	if err != nil {
		return nil, err
	}
	return c.convertBlock(out, slot)
}

// getBlock issues the shared getBlock call shape against either endpoint.
// Encoding is base64: the SDK's battle-tested decode path, yielding the same
// fully-parsed transaction structs as the json encoding.
func (c *Client) getBlock(ctx context.Context, slot uint64, client *rpc.Client) (*rpc.GetBlockResult, error) {
	out, err := client.GetBlockWithOpts(ctx, slot, &rpc.GetBlockOpts{
		Encoding:                       solana.EncodingBase64,
		TransactionDetails:             rpc.TransactionDetailsFull,
		Commitment:                     c.commitment,
		Rewards:                        &c.rewards,
		MaxSupportedTransactionVersion: c.maxTxVersion,
	})
	if err != nil {
		return nil, classifyBlockError(fmt.Errorf("getBlock %d failed: %w",
			slot, redactClientError(err)))
	}
	if out == nil {
		// Defensive: the library converts a null result into its own
		// sentinel before returning, so this path should be unreachable.
		return nil, errNotConfirmed
	}
	return out, nil
}

// classifyBlockError maps library-reported transport outcomes to package
// sentinels. Library sentinel comparison precedes error-code inspection
// because a null getBlock result arrives as a plain error value, not as an
// RPCError object.
func classifyBlockError(err error) error {
	if stderrors.Is(err, rpc.ErrNotConfirmed) {
		return errNotConfirmed
	}

	var rpcErr *jsonrpc.RPCError
	if !stderrors.As(err, &rpcErr) {
		return err
	}

	switch rpcErr.Code {
	case rpcCodeSlotSkipped, rpcCodeLongTermStorageSlotSkipped:
		return fmt.Errorf("%w: %s", errSlotSkipped, rpcErr.Message)
	case rpcCodeBlockNotAvailable:
		return fmt.Errorf("%w: %s", errBlockNotAvailable, rpcErr.Message)
	case rpcCodeBlockStatusNotAvailable:
		return fmt.Errorf("%w: %s", errBlockStatusPending, rpcErr.Message)
	case rpcCodeBlockCleanedUp:
		return fmt.Errorf("%w: %s", errBlockCleanedUp, rpcErr.Message)
	case rpcCodeUnsupportedTransactionVersion:
		return fmt.Errorf("getBlock rejected by node: %s", rpcErr.Message)
	default:
		return fmt.Errorf("getBlock RPC error %d: %s", rpcErr.Code, rpcErr.Message)
	}
}

// NextBlock returns the lowest slot above slot that holds a block at the
// configured commitment, and that block's parent slot. It returns
// errNoNextBlock when the endpoint has no such block yet.
func (c *Client) NextBlock(ctx context.Context, slot uint64) (next, parent uint64, err error) {
	return c.nextBlock(ctx, slot, c.client)
}

// NextBlockFromArchive is NextBlock on the archive endpoint. Fails with
// errArchiveNotConfigured when no archive endpoint is configured (no RPC is
// issued).
func (c *Client) NextBlockFromArchive(ctx context.Context, slot uint64) (next, parent uint64, err error) {
	if c.archiveClient == nil {
		return 0, 0, errArchiveNotConfigured
	}
	return c.nextBlock(ctx, slot, c.archiveClient)
}

// nextBlock finds the block with getBlocksWithLimit and reads its parent slot
// with a getBlock call that returns no transactions.
func (c *Client) nextBlock(ctx context.Context, slot uint64, client *rpc.Client) (uint64, uint64, error) {
	slots, err := client.GetBlocksWithLimit(ctx, slot+1, 1, c.commitment)
	c.countRPCError(ctx, "getBlocksWithLimit", err)
	if err != nil {
		return 0, 0, fmt.Errorf("getBlocksWithLimit %d failed: %w", slot+1, redactClientError(err))
	}
	if slots == nil || len(*slots) == 0 {
		return 0, 0, errNoNextBlock
	}
	next := (*slots)[0]
	out, err := c.getBlockHeader(ctx, next, client)
	if err != nil {
		return 0, 0, err
	}
	return next, out.ParentSlot, nil
}

// GetBlockHeader returns the block at slot without its transactions or
// rewards.
func (c *Client) GetBlockHeader(ctx context.Context, slot uint64) (*Block, error) {
	out, err := c.getBlockHeader(ctx, slot, c.client)
	if err != nil {
		return nil, err
	}
	return &Block{
		Slot:              slot,
		ParentSlot:        out.ParentSlot,
		Blockhash:         out.Blockhash.String(),
		PreviousBlockhash: out.PreviousBlockhash.String(),
	}, nil
}

// getBlockHeader issues a getBlock call that returns no transactions or
// rewards against either endpoint.
func (c *Client) getBlockHeader(ctx context.Context, slot uint64, client *rpc.Client) (*rpc.GetBlockResult, error) {
	rewards := false
	out, err := client.GetBlockWithOpts(ctx, slot, &rpc.GetBlockOpts{
		TransactionDetails:             rpc.TransactionDetailsNone,
		Commitment:                     c.commitment,
		Rewards:                        &rewards,
		MaxSupportedTransactionVersion: c.maxTxVersion,
	})
	if err != nil {
		err = classifyBlockError(fmt.Errorf("getBlock %d failed: %w", slot, redactClientError(err)))
	}
	c.countRPCError(ctx, "getBlock", err)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errNotConfirmed
	}
	return out, nil
}

// Account is an account as getMultipleAccounts returns it: the program that
// owns it, and its data.
type Account struct {
	Owner solana.PublicKey
	Data  []byte
}

// GetFinalAccounts reads the accounts at keys from the newest finalized slot
// and returns that slot, with the accounts in the order of keys and nil where
// an account does not exist. A minSlot above zero makes the node refuse the
// read until its newest finalized slot reaches minSlot; that refusal, or an
// answer below minSlot, returns errMinContextSlot.
func (c *Client) GetFinalAccounts(ctx context.Context, keys []solana.PublicKey, minSlot uint64) (uint64, []*Account, error) {
	opts := &rpc.GetMultipleAccountsOpts{
		Encoding:   solana.EncodingBase64,
		Commitment: commitmentFinalized,
	}
	if minSlot > 0 {
		opts.MinContextSlot = &minSlot
	}
	out, err := c.client.GetMultipleAccountsWithOpts(ctx, keys, opts)
	// A node behind minSlot is waited out by the caller, so its refusal is not
	// counted as an error, as a block not available yet is not.
	if rpcErr, ok := stderrors.AsType[*jsonrpc.RPCError](err); ok && rpcErr.Code == rpcCodeMinContextSlotNotReached {
		return 0, nil, fmt.Errorf("getMultipleAccounts: %w: %s", errMinContextSlot, rpcErr.Message)
	}
	c.countRPCError(ctx, "getMultipleAccounts", err)
	if err != nil {
		return 0, nil, fmt.Errorf("getMultipleAccounts failed: %w", redactClientError(err))
	}
	if out.Context.Slot < minSlot {
		return 0, nil, fmt.Errorf("getMultipleAccounts: %w: answered at slot %d, below %d", errMinContextSlot, out.Context.Slot, minSlot)
	}
	if len(out.Value) != len(keys) {
		return 0, nil, fmt.Errorf("getMultipleAccounts returned %d accounts for %d keys", len(out.Value), len(keys))
	}
	accounts := make([]*Account, len(keys))
	for i, account := range out.Value {
		if account != nil {
			accounts[i] = &Account{Owner: account.Owner, Data: account.Data.GetBinary()}
		}
	}
	return out.Context.Slot, accounts, nil
}

// GetFinalTokenAccounts returns the addresses of owner's token accounts of
// mint at the newest finalized slot, and that slot.
func (c *Client) GetFinalTokenAccounts(ctx context.Context, owner, mint solana.PublicKey) (uint64, []solana.PublicKey, error) {
	// Only the addresses are used, so the node sends none of the accounts'
	// data.
	var none uint64
	out, err := c.client.GetTokenAccountsByOwner(ctx, owner, &rpc.GetTokenAccountsConfig{Mint: &mint}, &rpc.GetTokenAccountsOpts{
		Commitment: commitmentFinalized,
		Encoding:   solana.EncodingBase64,
		DataSlice:  &rpc.DataSlice{Offset: &none, Length: &none},
	})
	c.countRPCError(ctx, "getTokenAccountsByOwner", err)
	if err != nil {
		return 0, nil, fmt.Errorf("getTokenAccountsByOwner failed: %w", redactClientError(err))
	}
	keys := make([]solana.PublicKey, len(out.Value))
	for i, account := range out.Value {
		keys[i] = account.Pubkey
	}
	return out.Context.Slot, keys, nil
}

// GetFinalOwnerAccounts reads mint and owner's token accounts of it, with their data, at the newest finalized slot.
// It returns that slot, the accounts' keys in ascending order of their addresses as statements write them, and the
// mint followed by the accounts in that order, as GetFinalAccounts returns them. Neither call can be asked for a
// given slot, so both go in one JSON-RPC batch. A provider can answer the calls of one batch from nodes at different
// slots, and GetFinalOwnerAccounts then returns errSlotsDiffer.
func (c *Client) GetFinalOwnerAccounts(ctx context.Context, owner, mint solana.PublicKey) (uint64, []solana.PublicKey, []*Account, error) {
	opts := map[string]any{"encoding": solana.EncodingBase64, "commitment": commitmentFinalized}
	answers, err := c.client.RPCCallBatch(ctx, jsonrpc.RPCRequests{
		jsonrpc.NewRequest("getMultipleAccounts", []solana.PublicKey{mint}, opts),
		jsonrpc.NewRequest("getTokenAccountsByOwner", owner, map[string]any{"mint": mint}, opts),
	})
	// A failed request carries both calls, so it is counted once.
	c.countRPCError(ctx, "ownerAccountsBatch", err)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("getMultipleAccounts and getTokenAccountsByOwner batch failed: %w", redactClientError(err))
	}
	var read rpc.GetMultipleAccountsResult
	var owned rpc.GetTokenAccountsResult
	readErr, ownedErr := batchResult(answers, 0, &read), batchResult(answers, 1, &owned)
	c.countRPCError(ctx, "getMultipleAccounts", readErr)
	c.countRPCError(ctx, "getTokenAccountsByOwner", ownedErr)
	if err := cmp.Or(readErr, ownedErr); err != nil {
		return 0, nil, nil, fmt.Errorf("getMultipleAccounts and getTokenAccountsByOwner batch failed: %w", redactClientError(err))
	}
	if len(read.Value) != 1 {
		return 0, nil, nil, fmt.Errorf("getMultipleAccounts returned %d accounts for the mint", len(read.Value))
	}
	if read.Context.Slot != owned.Context.Slot {
		return 0, nil, nil, fmt.Errorf("%w: the mint at slot %d, the owner's accounts at slot %d", errSlotsDiffer, read.Context.Slot, owned.Context.Slot)
	}
	slices.SortFunc(owned.Value, func(a, b *rpc.TokenAccount) int { return strings.Compare(a.Pubkey.String(), b.Pubkey.String()) })
	keys := make([]solana.PublicKey, len(owned.Value))
	accounts := make([]*Account, 1, len(owned.Value)+1)
	if m := read.Value[0]; m != nil {
		accounts[0] = &Account{Owner: m.Owner, Data: m.Data.GetBinary()}
	}
	for i, a := range owned.Value {
		keys[i] = a.Pubkey
		accounts = append(accounts, &Account{Owner: a.Account.Owner, Data: a.Account.Data.GetBinary()})
	}
	return read.Context.Slot, keys, accounts, nil
}

// batchResult decodes the result of the call with id in a JSON-RPC batch's answers into out, or returns its error.
func batchResult(answers jsonrpc.RPCResponses, id int, out any) error {
	answer := answers.GetByID(id)
	if answer == nil {
		return fmt.Errorf("no answer to call %d of the batch", id)
	}
	if answer.Error != nil {
		return answer.Error
	}
	return answer.GetObject(out)
}

// redactClientError routes an SDK error to the right redaction shape. The
// SDK's jsonrpc client embeds the full endpoint URL as plain text in its
// decode-failure and missing-response errors, where no *url.Error exists for
// utils.RedactHTTPError to rebuild. The SDK's own shapes carry no URL and
// keep their chains (RPCError and the null-result sentinel feed
// classifyBlockError), transport failures rebuild through
// utils.RedactHTTPError with their chain intact, and only when a URL is
// actually embedded in the rendered text is the message scrubbed and rebuilt
// as a plain error, because nothing downstream inspects that chain.
func redactClientError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *jsonrpc.RPCError
	if stderrors.As(err, &rpcErr) || stderrors.Is(err, rpc.ErrNotConfirmed) {
		return err
	}
	if _, ok := stderrors.AsType[*url.Error](err); ok {
		return utils.RedactHTTPError(err)
	}
	msg := err.Error()
	if redacted := utils.RedactURLsInMessage(msg); redacted != msg {
		return fmt.Errorf("%s", redacted)
	}
	return err
}

// GetSlot returns the current tip at the configured commitment. On Solana
// the slot is the fetch height, so this both bounds backfill and serves the
// chains.Fetcher tip query.
func (c *Client) GetSlot(ctx context.Context) (uint64, error) {
	slot, err := c.client.GetSlot(ctx, c.commitment)
	c.countRPCError(ctx, "getSlot", err)
	if err != nil {
		return 0, fmt.Errorf("getSlot failed: %w", redactClientError(err))
	}
	return slot, nil
}

// commitmentFinalized is the finalized commitment passed to the tip getSlot
// query serving FetchFinalizedBlockNumber: finalized slots never reorg, so
// the finalized tip is the generic walk-back floor. Sent as a raw string
// rather than through a library constant keeps the SDK surface used here
// unchanged from the spike-verified shape.
const commitmentFinalized = rpc.CommitmentType("finalized")

// GetFinalizedSlot returns the finalized tip. It is the fetcher-side floor
// of the reorg walk-back: finalized slots are never reorged, so no slot
// below it can be rolled back from under the walk.
func (c *Client) GetFinalizedSlot(ctx context.Context) (uint64, error) {
	slot, err := c.client.GetSlot(ctx, commitmentFinalized)
	c.countRPCError(ctx, "getSlotFinalized", err)
	if err != nil {
		return 0, fmt.Errorf("getSlot (finalized) failed: %w", redactClientError(err))
	}
	return slot, nil
}

// GetFirstAvailableBlock returns the slot of the lowest confirmed block the
// endpoint has not purged. Full nodes hold only days of ledger, so this
// documents the archive floor behind the archive_rpc_url routing: once
// backfill reaches it, older slots only come from an archive endpoint.
func (c *Client) GetFirstAvailableBlock(ctx context.Context) (uint64, error) {
	slot, err := c.client.GetFirstAvailableBlock(ctx)
	c.countRPCError(ctx, "getFirstAvailableBlock", err)
	if err != nil {
		return 0, fmt.Errorf("getFirstAvailableBlock failed: %w", redactClientError(err))
	}
	return slot, nil
}

// GetGenesisHash returns the endpoint's genesis hash, the permanent identity
// of the cluster it serves. Connect compares it against the per-network
// genesis table so a config pointed at another cluster's RPC refuses to
// start instead of indexing that cluster under its own collection names.
func (c *Client) GetGenesisHash(ctx context.Context) (string, error) {
	hash, err := c.client.GetGenesisHash(ctx)
	c.countRPCError(ctx, "getGenesisHash", err)
	if err != nil {
		return "", fmt.Errorf("getGenesisHash failed: %w", redactClientError(err))
	}
	return hash.String(), nil
}

// Close releases idle pooled connections on both endpoints.
func (c *Client) Close() error {
	if c.client != nil {
		_ = c.client.Close()
	}
	if c.archiveClient != nil {
		_ = c.archiveClient.Close()
	}
	return nil
}

// convertBlock maps the SDK block response into the package's local types.
// Null-safe: blockTime/commission/computeUnits may be null, and empty
// collections stay nil rather than being invented.
func (c *Client) convertBlock(result *rpc.GetBlockResult, slot uint64) (*Block, error) {
	transactions := make([]Transaction, 0, len(result.Transactions))
	for i := range result.Transactions {
		tx, err := convertTransactionWithMeta(&result.Transactions[i], slot, i)
		if err != nil {
			return nil, err
		}
		transactions = append(transactions, *tx)
	}

	block := &Block{
		Slot:              slot,
		ParentSlot:        result.ParentSlot,
		Blockhash:         result.Blockhash.String(),
		PreviousBlockhash: result.PreviousBlockhash.String(),
		Transactions:      transactions,
		Rewards:           convertRewards(result.Rewards),
	}
	if result.BlockTime != nil {
		unix := int64(*result.BlockTime)
		block.BlockTime = &unix
	}
	return block, nil
}

// convertTransactionWithMeta decodes one versioned transaction and its
// metadata. Program IDs and account lists are resolved from compiled
// instruction indices against the static keys plus the ALT-loaded
// writable/readonly keys, in the order the runtime concatenates them.
func convertTransactionWithMeta(twm *rpc.TransactionWithMeta, slot uint64, txIndex int) (*Transaction, error) {
	tx, err := twm.GetTransaction()
	if err != nil {
		return nil, fmt.Errorf("failed to decode transaction %d of slot %d: %w", txIndex, slot, err)
	}

	staticKeys := pubkeysToStrings(tx.Message.AccountKeys)
	var loadedWritable, loadedReadonly []string
	if twm.Meta != nil {
		loadedWritable = pubkeysToStrings(twm.Meta.LoadedAddresses.Writable)
		loadedReadonly = pubkeysToStrings(twm.Meta.LoadedAddresses.ReadOnly)
	}

	committed := make([]string, 0, len(staticKeys)+len(loadedWritable)+len(loadedReadonly))
	committed = append(committed, staticKeys...)
	committed = append(committed, loadedWritable...)
	committed = append(committed, loadedReadonly...)

	out := &Transaction{
		Signature:       firstSignature(tx),
		RecentBlockhash: tx.Message.RecentBlockhash.String(),
		AccountKeys:     staticKeys,
		LoadedAddresses: append(loadedWritable, loadedReadonly...),
		Instructions:    convertOuterInstructions(tx.Message.Instructions, committed),
	}

	if twm.Version < 0 {
		out.Version = "legacy"
	} else {
		out.Version = strconv.Itoa(int(twm.Version))
	}

	if twm.Meta == nil {
		return out, nil
	}

	if twm.Meta.Err != nil {
		if raw, err := json.Marshal(twm.Meta.Err); err == nil {
			out.Err = string(raw)
		} else {
			out.Err = fmt.Sprintf("%v", twm.Meta.Err)
		}
	}
	out.Fee = twm.Meta.Fee
	out.ComputeUnitsConsumed = twm.Meta.ComputeUnitsConsumed
	out.LogMessages = twm.Meta.LogMessages
	out.PreBalances = twm.Meta.PreBalances
	out.PostBalances = twm.Meta.PostBalances
	out.PreTokenBalances = convertTokenBalances(twm.Meta.PreTokenBalances)
	out.PostTokenBalances = convertTokenBalances(twm.Meta.PostTokenBalances)
	out.InnerInstructions = convertInnerInstructions(twm.Meta.InnerInstructions, committed)

	return out, nil
}

// firstSignature extracts the transaction's primary signature: the first
// entry of the decoded signature list. An empty transaction yields "".
func firstSignature(tx *solana.Transaction) string {
	if len(tx.Signatures) == 0 {
		return ""
	}
	return tx.Signatures[0].String()
}

// pubkeysToStrings maps a slice of SDK pubkeys to base58 strings.
func pubkeysToStrings(keys solana.PublicKeySlice) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = key.String()
	}
	return out
}

// convertOuterInstructions resolves compiled outer instructions against the
// full account-key list. Outer instructions have a nil StackHeight (the RPC
// only reports stack depth for CPI instructions).
func convertOuterInstructions(instrs []solana.CompiledInstruction, keys []string) []Instruction {
	if len(instrs) == 0 {
		return nil
	}
	out := make([]Instruction, 0, len(instrs))
	for _, ci := range instrs {
		out = append(out, newInstruction(
			uint64(ci.ProgramIDIndex), ci.Accounts, ci.Data.String(),
			nil, keys,
		))
	}
	return out
}

// convertInnerInstructions resolves one transaction's CPI instruction groups,
// each tied to its parent outer instruction's index.
func convertInnerInstructions(groups []rpc.InnerInstruction, keys []string) []InnerInstructionGroup {
	if len(groups) == 0 {
		return nil
	}
	out := make([]InnerInstructionGroup, 0, len(groups))
	for _, group := range groups {
		inner := make([]Instruction, 0, len(group.Instructions))
		for _, ci := range group.Instructions {
			stackHeight := ci.StackHeight
			inner = append(inner, newInstruction(
				uint64(ci.ProgramIDIndex), ci.Accounts, ci.Data.String(),
				&stackHeight, keys,
			))
		}
		out = append(out, InnerInstructionGroup{Index: group.Index, Instructions: inner})
	}
	return out
}

// newInstruction assembles a resolved instruction. Account-index resolution
// degrades to an empty string on out-of-range indices instead of failing the
// whole block: node data is expected well-formed, and a single malformed
// entry must not cost an otherwise complete document set (the EVM adapter
// makes the same trade with its zero-address fallback).
func newInstruction(programIDIndex uint64, accountIdx []uint16, data string, stackHeight *uint16, keys []string) Instruction {
	return Instruction{
		ProgramID:   resolveKey(keys, programIDIndex),
		Accounts:    resolveAccounts(keys, accountIdx),
		Data:        data,
		StackHeight: stackHeight,
	}
}

// resolveKey returns the base58 pubkey at the given index, or "" when
// out of bounds.
func resolveKey(keys []string, idx uint64) string {
	if idx < uint64(len(keys)) {
		return keys[idx]
	}
	return ""
}

// resolveAccounts maps compiled account indices to base58 pubkeys, keeping
// order and collapsing out-of-range entries to "".
func resolveAccounts(keys []string, idxs []uint16) []string {
	if len(idxs) == 0 {
		return nil
	}
	out := make([]string, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, resolveKey(keys, uint64(idx)))
	}
	return out
}

// convertTokenBalances maps pre/postTokenBalances entries; amount stays a
// raw string because token amounts can exceed int64.
func convertTokenBalances(balances []rpc.TokenBalance) []TokenBalance {
	if len(balances) == 0 {
		return nil
	}
	out := make([]TokenBalance, 0, len(balances))
	for _, tb := range balances {
		entry := TokenBalance{
			AccountIndex: tb.AccountIndex,
			Mint:         tb.Mint.String(),
		}
		if tb.Owner != nil {
			entry.Owner = tb.Owner.String()
		}
		if tb.ProgramId != nil {
			entry.ProgramID = tb.ProgramId.String()
		}
		if tb.UiTokenAmount != nil {
			entry.Amount = tb.UiTokenAmount.Amount
			entry.Decimals = tb.UiTokenAmount.Decimals
		}
		out = append(out, entry)
	}
	return out
}

// convertRewards maps per-block reward entries, keeping the signed lamports
// and the pointer-valued commission (only voting/staking rewards have one).
func convertRewards(rewards []rpc.BlockReward) []Reward {
	if len(rewards) == 0 {
		return nil
	}
	out := make([]Reward, 0, len(rewards))
	for _, r := range rewards {
		entry := Reward{
			Pubkey:      r.Pubkey.String(),
			Lamports:    r.Lamports,
			PostBalance: r.PostBalance,
			RewardType:  string(r.RewardType),
		}
		if r.Commission != nil {
			commission := *r.Commission
			entry.Commission = &commission
		}
		out = append(out, entry)
	}
	return out
}

// countRPCError counts a failed RPC call. Not-yet-produced slots (null
// result), not-available and skipped slots are routine near-tip outcomes on
// Solana, so they are not failures; a cleaned-up block is counted because it
// signals the archive floor being reached.
func (c *Client) countRPCError(ctx context.Context, method string, err error) {
	if c.rpcErrors == nil || err == nil || isContextError(err) || isExpectedOutcome(err) {
		return
	}
	c.rpcErrors.Add(ctx, 1, metric.WithAttributes(
		semconv.RPCMethod(method),
		attribute.String("error.type", rpcErrorType(err)),
	))
}

// isExpectedOutcome reports whether err classifies a routine missing-slot
// condition instead of a failure (see countRPCError).
func isExpectedOutcome(err error) bool {
	for _, sentinel := range []error{
		errNotConfirmed,
		errBlockNotAvailable,
		errBlockStatusPending,
		errSlotSkipped,
		errArchiveNotConfigured,
	} {
		if stderrors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// rpcErrorType maps err to an error.type value, so dashboards can separate
// rate-limited provider responses (429) and method-missing endpoints from
// other failures, matching the EVM dashboard vocabulary.
func rpcErrorType(err error) string {
	if httpErr, ok := stderrors.AsType[*httpStatusError](err); ok {
		if httpErr.status == http.StatusTooManyRequests {
			return "rate_limited"
		}
		return "http_error"
	}
	if rpcErr, ok := stderrors.AsType[*jsonrpc.RPCError](err); ok {
		if rpcErr.Code == jsonRPCMethodNotFound {
			return "method_not_found"
		}
		return "rpc_error"
	}
	if isContextError(err) {
		return "timeout"
	}
	return "_OTHER"
}

// isContextError reports whether err was caused by context cancellation or
// deadline expiry.
func isContextError(err error) bool {
	return stderrors.Is(err, context.Canceled) ||
		stderrors.Is(err, context.DeadlineExceeded) ||
		stderrors.Is(err, os.ErrDeadlineExceeded)
}
