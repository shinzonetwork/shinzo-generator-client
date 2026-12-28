package tron

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"net/url"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// What tokens mode reads. All of it is the SolidityNode view, which holds final
// blocks only. Blocks come from the gRPC API because the wallet API renders
// them as JSON, which can drop bytes the transactions root covers.
const (
	endpointSolidityGetBlock            = "/walletsolidity/getblock"
	endpointSolidityGetTxInfoByBlockNum = "/walletsolidity/gettransactioninfobyblocknum"
	endpointSolidityTriggerConstant     = "/walletsolidity/triggerconstantcontract"

	methodSolidityGetBlock            = "walletsolidity_getblock"
	methodSolidityGetTxInfoByBlockNum = "walletsolidity_gettransactioninfobyblocknum"
	methodSolidityTriggerConstant     = "walletsolidity_triggerconstantcontract"

	grpcGetNowBlock   = "/protocol.WalletSolidity/GetNowBlock"
	grpcGetBlockByNum = "/protocol.WalletSolidity/GetBlockByNum"

	// zeroAddress is the address simulated calls are made from.
	zeroAddress = "410000000000000000000000000000000000000000"

	// grpcPingAfter is how long a connection with a call waiting may stay silent
	// before it is pinged, and grpcPingTimeout how long the answer may take before
	// the connection is replaced. Calls every few seconds leave no silence to ping
	// in.
	grpcPingAfter   = 20 * time.Second
	grpcPingTimeout = 10 * time.Second

	// numberMessageNum is the field of the NumberMessage that GetBlockByNum takes.
	numberMessageNum protowire.Number = 1
)

// errGRPCURL is returned for a tron.grpc_url that does not name a host and
// whether to use TLS.
var errGRPCURL = stderrors.New("tron.grpc_url must start with https://, or http:// for an endpoint without TLS")

// errUnknownFinalBlock is returned when the node has no block at a height the
// chain has finalized.
var errUnknownFinalBlock = stderrors.New("node has no final block")

// rawCodec passes protobuf messages through as the bytes on the wire.
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }

func (rawCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("marshal %T: not bytes", v) //nolint:err113
	}
	return b, nil
}

func (rawCodec) Unmarshal(data []byte, v any) error {
	b, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("unmarshal into %T: not a byte slice", v) //nolint:err113
	}
	*b = append([]byte(nil), data...)
	return nil
}

// dialGRPC prepares the connection to the gRPC endpoint. The first call opens
// it. apiKey goes with every call when set.
func (c *Client) dialGRPC(endpoint, apiKey string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errGRPCURL
	}
	transport := insecure.NewCredentials()
	if u.Scheme == "https" {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	c.grpcAPIKey = apiKey
	c.conn, err = grpc.NewClient(u.Host,
		grpc.WithTransportCredentials(transport),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawCodec{})),
		// A call that times out leaves the connection in use, so without pings one
		// that died silently would never be replaced.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: grpcPingAfter, Timeout: grpcPingTimeout}),
	)
	return err
}

// callGRPC returns the node's protobuf answer to a unary call as the node encoded it.
func (c *Client) callGRPC(ctx context.Context, method string, request []byte) ([]byte, error) {
	if c.httpClient.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.httpClient.Timeout)
		defer cancel()
	}
	if c.grpcAPIKey != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, c.apiKeyHeader, c.grpcAPIKey)
	}
	var answer []byte
	if err := c.conn.Invoke(ctx, method, request, &answer); err != nil {
		err = fmt.Errorf("tron %s: %w", method, err)
		c.countRPCError(ctx, method, err)
		return nil, err
	}
	return answer, nil
}

// GetNewestFinalBlock returns the newest final block, protobuf-encoded.
func (c *Client) GetNewestFinalBlock(ctx context.Context) ([]byte, error) {
	return c.callGRPC(ctx, grpcGetNowBlock, nil)
}

// GetFinalBlock returns the final block at height num, protobuf-encoded.
func (c *Client) GetFinalBlock(ctx context.Context, num int64) ([]byte, error) {
	request := protowire.AppendVarint(protowire.AppendTag(nil, numberMessageNum, protowire.VarintType), uint64(num)) //nolint:gosec // a height is never negative
	block, err := c.callGRPC(ctx, grpcGetBlockByNum, request)
	if err != nil {
		return nil, err
	}
	// The node answers an unknown height with an empty message.
	if len(block) == 0 {
		return nil, fmt.Errorf("%w at height %d", errUnknownFinalBlock, num)
	}
	return block, nil
}

// GetNewestFinalHeader returns the newest final block without its transactions.
func (c *Client) GetNewestFinalHeader(ctx context.Context) (*Block, error) {
	return c.blockBy(ctx, methodSolidityGetBlock, endpointSolidityGetBlock, map[string]bool{"detail": false}, "final block unavailable")
}

// GetFinalHeight returns the height of the newest final block.
func (c *Client) GetFinalHeight(ctx context.Context) (int64, error) {
	block, err := c.GetNewestFinalHeader(ctx)
	if err != nil {
		return 0, err
	}
	return block.BlockHeader.RawData.Number, nil
}

// GetFinalReceipts returns the receipts of the final block at height num.
func (c *Client) GetFinalReceipts(ctx context.Context, num int64) ([]*TransactionInfo, error) {
	return c.transactionInfo(ctx, methodSolidityGetTxInfoByBlockNum, endpointSolidityGetTxInfoByBlockNum, num)
}

// CallFinalState simulates the creation of a contract with code as its
// constructor on the newest final state, and returns what the code returns.
func (c *Client) CallFinalState(ctx context.Context, code []byte) ([]byte, error) {
	data, err := c.post(ctx, methodSolidityTriggerConstant, endpointSolidityTriggerConstant, map[string]string{
		"owner_address": zeroAddress,
		"data":          hex.EncodeToString(code),
	})
	if err != nil {
		return nil, err
	}
	var answer struct {
		Result struct {
			Result  bool   `json:"result"`
			Message string `json:"message"`
		} `json:"result"`
		ConstantResult []string `json:"constant_result"`
		Transaction    struct {
			Ret []struct {
				Ret string `json:"ret"`
			} `json:"ret"`
		} `json:"transaction"`
	}
	if err := c.decodeResponse(ctx, methodSolidityTriggerConstant, endpointSolidityTriggerConstant, data, &answer); err != nil {
		return nil, err
	}
	message, _ := hex.DecodeString(answer.Result.Message)
	// java-tron answers any exception other than a contract validation error with code OTHER_ERROR and the message
	// "class <exception class> : <message>", so the class is what marks a call stopped at the CPU time limit
	// (TriggerConstantContractServlet and Program.OutOfTimeException at java-tron GreatVoyage-v4.8.2.4).
	if bytes.Contains(message, []byte("Program$OutOfTimeException")) {
		return nil, fmt.Errorf("%w: %w: %s", errCallFailed, chains.ErrCPUTimeout, message)
	}
	if len(answer.ConstantResult) != 1 || answer.ConstantResult[0] == "" {
		return nil, fmt.Errorf("%w: it returned nothing %s", errCallFailed, message)
	}
	// A reverted call still answers result true with its revert data; only the transaction's ret says FAILED.
	if !answer.Result.Result || (len(answer.Transaction.Ret) > 0 && answer.Transaction.Ret[0].Ret == "FAILED") {
		return nil, fmt.Errorf("%w: the node reports it failed %s", errCallFailed, message)
	}
	values, err := hex.DecodeString(answer.ConstantResult[0])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCallFailed, err)
	}
	return values, nil
}
