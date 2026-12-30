package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/bitcoin"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/cosmos"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/solana"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/tron"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/schema"
)

// errChainFlagsUnset is returned when --chain or --network is missing. The
// collection prefix is built from both, so neither has a default.
var errChainFlagsUnset = errors.New("--chain and --network are required")

func main() {
	if err := run(os.Args, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("build_schema", flag.ContinueOnError)
	listFiles := fs.Bool("list-files", false, "List collection filenames in apply order, one per line")
	chain := fs.String("chain", "", "Chain name for collection prefixes (e.g. Arbitrum). Required.")
	network := fs.String("network", "", "Network name for collection prefixes (e.g. Mainnet). Required.")
	adapter := fs.String("adapter", "", "Chain adapter to resolve collections from. Empty selects the default adapter.")
	mode := fs.String("mode", config.ChainModeFull, "Chain mode whose tables to print: full or tokens.")
	file := fs.String("file", "", "Single collection file to output (e.g. block.graphql). Default: full merged SDL.")
	// The prefix flag is still declared so legacy invocations get a targeted
	// migration error instead of a generic unknown-flag failure.
	prefix := fs.String("prefix", "", "Removed: use --chain, --network, and --adapter instead")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *prefix != "" {
		return errors.New("--prefix is no longer supported; use --chain, --network, and --adapter instead")
	}
	cfg, err := chainConfig(*chain, *network, *adapter, *mode)
	if err != nil {
		return err
	}
	c, err := resolveCollections(*adapter, cfg)
	if err != nil {
		return err
	}
	return emit(c, *listFiles, *file, stdout)
}

// resolveCollections builds the collection names for the requested adapter.
// The empty adapter keeps resolving to evm so pre-tron invocations behave as
// before; anything unknown fails loudly instead of silently defaulting.
func resolveCollections(adapter string, cfg *config.Config) (chains.Collections, error) {
	switch adapter {
	case "", config.DefaultChainAdapter:
		return evm.NewCollectionsFromConfig(cfg)
	case config.TronChainAdapter:
		return tron.NewCollectionsFromConfig(cfg)
	case config.BitcoinAdapter:
		return bitcoin.NewCollectionsFromConfig(cfg)
	case config.SolanaAdapter:
		return solana.NewCollectionsFromConfig(cfg)
	case config.CosmosChainAdapter:
		return cosmos.Factories(evm.Factories()).Collections(cfg)
	default:
		return nil, fmt.Errorf("chain adapter %q not supported: supported adapters are %s",
			adapter, strings.Join(config.SupportedChainAdapters, ", "))
	}
}

// emit writes the requested output for the resolved collections: the ordered
// collection file list, a single collection's SDL, or the full merged SDL.
func emit(c chains.Collections, listFiles bool, file string, stdout io.Writer) error {
	if listFiles {
		files, err := c.CollectionFiles()
		if err != nil {
			return err
		}
		for _, f := range files {
			if _, err := io.WriteString(stdout, f.File+"\n"); err != nil {
				return err
			}
		}
		return nil
	}
	var sdl string
	var err error
	if file != "" {
		sdl, err = collectionSDLByFile(c, file)
	} else {
		sdl, err = schema.LoadSchemaSDLForChain(c)
	}
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, sdl)
	return err
}

// chainConfig returns the config of the chain the flags select, or why they select none.
func chainConfig(chain, network, adapter, mode string) (*config.Config, error) {
	if chain == "" || network == "" {
		return nil, errChainFlagsUnset
	}
	if err := config.ValidateChainNames(chain, network); err != nil {
		return nil, err
	}
	if mode != config.ChainModeFull && mode != config.ChainModeTokens {
		return nil, fmt.Errorf("%w: got %q", config.ErrInvalidChainMode, mode)
	}
	if mode == config.ChainModeTokens && adapter != "" && !config.SupportsTokensMode(adapter) {
		return nil, fmt.Errorf("%w: the %q adapter has no tokens mode", config.ErrInvalidChainMode, adapter)
	}
	return &config.Config{Chain: config.ChainConfig{
		Name:    chain,
		Network: network,
		Adapter: adapter,
		Mode:    mode,
	}}, nil
}

// collectionSDLByFile looks up a single collection file's SDL from the chain's
// ordered pairs, so the CLI resolves every file through the same source as
// schema application and reports a clear error on unknown names.
func collectionSDLByFile(c chains.Collections, file string) (string, error) {
	files, err := c.CollectionFiles()
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.File == file {
			return f.SDL, nil
		}
	}
	return "", fmt.Errorf("collection file %q not found for prefix %s", file, c.Prefix())
}
