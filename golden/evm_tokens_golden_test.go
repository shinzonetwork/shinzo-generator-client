//go:build integration
// +build integration

package golden

// The evm tokens-mode spec: the evm spec with a fetcher built from the case's
// tokens-mode config and the four tables tokens mode stores.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shinzonetwork/shinzo-evidence-codec/rule"
	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
)

// usd1 is the USD1 contract on Ethereum and BSC; its total supply is in
// storage slot 0x35 on both.
const usd1 = "0x8d0d000ee44948fc98c9b98a4fa4921476f08b0d"

// tokensSpec is the spec of a tokens-mode case. ruleConfig names the chain and
// its assets for the codec's rule.
type tokensSpec interface {
	chainSpec
	ruleConfig() rule.Config
}

// evmTokensSpec implements chainSpec for a tokens-mode evm chain. captures is
// how many supply captures each of the case's blocks carries.
type evmTokensSpec struct {
	evmSpec
	cfg      *config.Config
	captures int
}

// tokensConfig is a tokens-mode config listing USD1, capturing its supply at
// every height that is a multiple of interval.
func tokensConfig(name string, chainID uint64, interval int64) *config.Config {
	return &config.Config{
		Chain: config.ChainConfig{
			Name: name, Network: "Mainnet", Mode: config.ChainModeTokens, ChainID: chainID,
			Tokens:               []config.Token{{Address: usd1, SupplySlot: "0x35"}},
			StateCaptureInterval: interval,
		},
		Indexer: config.IndexerConfig{MaxDocsPerTxn: 1000, ReceiptWorkers: 8},
	}
}

// goldenIdentity is a fixed secp256k1 identity, so the attestations a
// tokens-mode case signs are the same on every run.
func goldenIdentity(t *testing.T) identity.FullIdentity {
	t.Helper()
	key, err := crypto.PrivateKeyFromBytes(crypto.KeyTypeSecp256k1, bytes.Repeat([]byte{1}, 32))
	require.NoError(t, err)
	ident, err := identity.FromPrivateKey(key)
	require.NoError(t, err)
	return ident
}

func (s evmTokensSpec) server(t *testing.T, fixtures []chainFixture, mode receiptMode) *httptest.Server {
	return newFixtureRPCServer(evmFixtures(t, fixtures), mode.failBatchReceipts, s.cfg.Chain.ChainID).Server
}

// fetcher builds the fetcher from the case's config and connects it, as
// production does.
func (s evmTokensSpec) fetcher(t *testing.T, serverURL string) chains.Fetcher {
	cfg := *s.cfg
	cfg.Geth.NodeURL = serverURL
	fetcher, err := evm.NewFetcherFromConfig(&cfg)
	require.NoError(t, err)
	require.NoError(t, fetcher.Connect(context.Background()), "connect to the fixture server")
	return fetcher
}

func (s evmTokensSpec) assertCoverage(t *testing.T, raw any) {
	bundle, ok := raw.(*evm.BlockBundle)
	require.True(t, ok, "expected *evm.BlockBundle, got %T", raw)
	require.Len(t, bundle.StateCaptures, s.captures, "supply captures at block %s", bundle.Block.Number)
}

func (s evmTokensSpec) ruleConfig() rule.Config {
	return rule.Config{
		Chain:  fmt.Sprintf("eip155:%d", s.cfg.Chain.ChainID),
		Assets: []rule.Asset{{ID: strings.TrimPrefix(usd1, "0x"), SupplySlot: "0x35"}},
	}
}

func (evmTokensSpec) goldens() []goldenCollectionSpec {
	return tokenGoldenCollections
}

// tokenGoldenCollections are the tables a tokens-mode case freezes, in the
// order of chains.Collections.AllCollections.
var tokenGoldenCollections = []goldenCollectionSpec{
	{
		name:   "header",
		column: func(c chains.Collections) string { return c.AllCollections()[0] },
		fields: []string{"number", "hash", "parentHash", "timestamp", "raw"},
	},
	{
		name:   "evidence",
		column: func(c chains.Collections) string { return c.AllCollections()[1] },
		fields: []string{"blockNumber", "blockHash", "asset", "records", "proof"},
	},
	{
		name:   "stateCapture",
		column: func(c chains.Collections) string { return c.AllCollections()[2] },
		fields: []string{"blockNumber", "blockHash", "asset", "value", "proof"},
	},
	{
		name:   "blockAttestation",
		column: func(c chains.Collections) string { return c.AllCollections()[3] },
		fields: []string{"blockNumber", "blockHash", "statement", "signatureType", "signer", "signature"},
	},
}

// requireAcceptedByRule builds the codec rule's documents from a tokens-mode
// case's frozen tables, decoding each Blob field as a host does, and requires
// every frozen height to be accepted with goldenIdentity as the only listed
// signer.
func requireAcceptedByRule(t *testing.T, tc chainCase, frozen map[string][]byte) {
	t.Helper()
	spec, ok := tc.spec.(tokensSpec)
	require.True(t, ok, "%s: a tokens-mode case needs a tokensSpec", tc.folder)
	ruleConfig := spec.ruleConfig()
	ruleConfig.Signers, ruleConfig.Required = []string{hex.EncodeToString(goldenIdentity(t).PublicKey().Raw())}, 1
	chain, err := rule.New(ruleConfig)
	require.NoError(t, err)

	var headers []struct {
		Number    uint64
		Hash, Raw string
	}
	var evidence []struct {
		BlockNumber                      uint64
		BlockHash, Asset, Records, Proof string
	}
	var captures []struct {
		BlockNumber                    uint64
		BlockHash, Asset, Value, Proof string
	}
	var attestations []struct {
		BlockNumber                                 uint64
		Signer, SignatureType, Signature, Statement string
	}
	require.NoError(t, json.Unmarshal(frozen["header"], &headers))
	require.NoError(t, json.Unmarshal(frozen["evidence"], &evidence))
	require.NoError(t, json.Unmarshal(frozen["stateCapture"], &captures))
	require.NoError(t, json.Unmarshal(frozen["blockAttestation"], &attestations))
	decode := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	blob := func(s string) []byte {
		b := decode(s)
		require.NotEmpty(t, b)
		return b
	}

	require.NotEmpty(t, headers)
	for _, h := range headers {
		docs := rule.Documents{Headers: []rule.Header{{Hash: h.Hash, Raw: blob(h.Raw)}}}
		for _, e := range evidence {
			if e.BlockNumber == h.Number {
				// Solana Evidence has no proof, so whether a proof may be empty is left to the rule.
				docs.Evidence = append(docs.Evidence, rule.Evidence{BlockHash: e.BlockHash, Asset: e.Asset, Records: blob(e.Records), Proof: decode(e.Proof)})
			}
		}
		for _, c := range captures {
			if c.BlockNumber == h.Number {
				docs.Captures = append(docs.Captures, rule.Capture{BlockHash: c.BlockHash, Asset: c.Asset, Value: c.Value, Proof: blob(c.Proof)})
			}
		}
		for _, a := range attestations {
			if a.BlockNumber == h.Number {
				docs.Attestations = append(docs.Attestations, rule.Attestation{Signer: a.Signer, SignatureType: a.SignatureType, Signature: a.Signature, Statement: blob(a.Statement)})
			}
		}
		verdict := chain.Check(h.Number, nil, docs)
		require.True(t, verdict.Accepted, "block %d: %s %+v", h.Number, verdict.Reason, verdict.Results)
	}
}
