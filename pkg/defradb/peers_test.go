package defradb

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/client"
	"github.com/stretchr/testify/require"
)

const (
	testPeer1Addr = "127.0.0.1:4001"
	testPeer1ID   = "04.3b6a27bcceb6a42d62a3a8d02a6f0d73653215771de243a63ac048a18b59da29"
	testPeer1Full = testPeer1ID + "@" + testPeer1Addr
	testPeer2Addr = "192.168.1.100:4002"
	testPeer2ID   = "04.d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	testPeer2Full = testPeer2ID + "@" + testPeer2Addr
)

func TestBootstrapIntoPeers(t *testing.T) {
	tests := []struct {
		name           string
		input          []string
		expectedPeers  []client.PeerInfo
		expectedErrors int
	}{
		{
			name:  "valid single peer",
			input: []string{testPeer1Full},
			expectedPeers: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
			},
			expectedErrors: 0,
		},
		{
			name:  "valid multiple peers",
			input: []string{testPeer1Full, testPeer2Full},
			expectedPeers: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
				{
					Addresses: []string{testPeer2Addr},
					ID:        testPeer2ID,
				},
			},
			expectedErrors: 0,
		},
		{
			name:           "invalid peer format - missing @",
			input:          []string{"127.0.0.1:4001"},
			expectedPeers:  []client.PeerInfo{},
			expectedErrors: 1,
		},
		{
			name:           "invalid peer format - multiple @",
			input:          []string{testPeer1Full + "@extra"},
			expectedPeers:  []client.PeerInfo{},
			expectedErrors: 1,
		},
		{
			name:           "invalid peer format - empty id",
			input:          []string{"@" + testPeer1Addr},
			expectedPeers:  []client.PeerInfo{},
			expectedErrors: 1,
		},
		{
			name:           "empty input",
			input:          []string{},
			expectedPeers:  []client.PeerInfo{},
			expectedErrors: 0,
		},
		{
			name:  "mixed valid and invalid peers",
			input: []string{testPeer1Full, "invalid", testPeer2Full},
			expectedPeers: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
				{
					Addresses: []string{testPeer2Addr},
					ID:        testPeer2ID,
				},
			},
			expectedErrors: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peers, errors := BootstrapIntoPeers(tt.input)

			if len(errors) != tt.expectedErrors {
				t.Errorf("Expected %d errors, got %d", tt.expectedErrors, len(errors))
			}

			if len(peers) != len(tt.expectedPeers) {
				t.Errorf("Expected %d peers, got %d", len(tt.expectedPeers), len(peers))
			}

			for i, expectedPeer := range tt.expectedPeers {
				if i >= len(peers) {
					t.Errorf("Expected peer at index %d but got none", i)
					continue
				}

				actualPeer := peers[i]
				if actualPeer.ID != expectedPeer.ID {
					t.Errorf("Expected peer ID %s, got %s", expectedPeer.ID, actualPeer.ID)
				}

				if len(actualPeer.Addresses) != len(expectedPeer.Addresses) {
					t.Errorf("Expected %d addresses, got %d", len(expectedPeer.Addresses), len(actualPeer.Addresses))
				}

				for j, expectedAddr := range expectedPeer.Addresses {
					if j >= len(actualPeer.Addresses) {
						t.Errorf("Expected address at index %d but got none", j)
						continue
					}
					if actualPeer.Addresses[j] != expectedAddr {
						t.Errorf("Expected address %s, got %s", expectedAddr, actualPeer.Addresses[j])
					}
				}
			}
		})
	}
}

func TestPeersIntoBootstrap(t *testing.T) {
	tests := []struct {
		name                 string
		input                []client.PeerInfo
		expectedBootstrap    []string
		expectedErrors       int
		expectedErrorIndices []int
	}{
		{
			name: "valid single peer",
			input: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
			},
			expectedBootstrap: []string{testPeer1Full},
			expectedErrors:    0,
		},
		{
			name: "valid multiple peers",
			input: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
				{
					Addresses: []string{testPeer2Addr},
					ID:        testPeer2ID,
				},
			},
			expectedBootstrap: []string{
				testPeer1Full,
				testPeer2Full,
			},
			expectedErrors: 0,
		},
		{
			name: "peer with empty ID",
			input: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        "",
				},
			},
			expectedBootstrap:    []string{},
			expectedErrors:       1,
			expectedErrorIndices: []int{0},
		},
		{
			name: "peer with no addresses",
			input: []client.PeerInfo{
				{
					Addresses: []string{},
					ID:        testPeer1ID,
				},
			},
			expectedBootstrap:    []string{},
			expectedErrors:       1,
			expectedErrorIndices: []int{0},
		},
		{
			name: "peer with multiple addresses - uses first",
			input: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr, testPeer2Addr, "10.0.0.1:4003"},
					ID:        testPeer1ID,
				},
			},
			expectedBootstrap: []string{testPeer1Full},
			expectedErrors:    0,
		},
		{
			name:              "empty input",
			input:             []client.PeerInfo{},
			expectedBootstrap: []string{},
			expectedErrors:    0,
		},
		{
			name: "mixed valid and invalid peers",
			input: []client.PeerInfo{
				{
					Addresses: []string{testPeer1Addr},
					ID:        testPeer1ID,
				},
				{
					Addresses: []string{testPeer2Addr},
					ID:        "",
				},
				{
					Addresses: []string{},
					ID:        testPeer2ID,
				},
			},
			expectedBootstrap:    []string{testPeer1Full},
			expectedErrors:       2,
			expectedErrorIndices: []int{1, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bootstrapPeers, errors := PeersIntoBootstrap(tt.input)

			if len(errors) != tt.expectedErrors {
				t.Errorf("Expected %d errors, got %d", tt.expectedErrors, len(errors))
			}

			if len(bootstrapPeers) != len(tt.expectedBootstrap) {
				t.Errorf("Expected %d bootstrap peers, got %d", len(tt.expectedBootstrap), len(bootstrapPeers))
			}

			for i, expectedBootstrap := range tt.expectedBootstrap {
				if i >= len(bootstrapPeers) {
					t.Errorf("Expected bootstrap peer at index %d but got none", i)
					continue
				}
				if bootstrapPeers[i] != expectedBootstrap {
					t.Errorf("Expected bootstrap peer %s, got %s", expectedBootstrap, bootstrapPeers[i])
				}
			}

			// Verify error indices if specified
			if tt.expectedErrorIndices != nil {
				for i, expectedIdx := range tt.expectedErrorIndices {
					if i >= len(errors) {
						t.Errorf("Expected error at index %d but got none", i)
						continue
					}
					// Check that the error message contains the expected index
					errorMsg := errors[i].Error()
					expectedIdxStr := fmt.Sprintf("index %d", expectedIdx)
					if !strings.Contains(errorMsg, expectedIdxStr) {
						t.Errorf("Expected error message to contain '%s', got: %s", expectedIdxStr, errorMsg)
					}
				}
			}
		})
	}
}

func TestBootstrapIntoPeersAndBack(t *testing.T) {
	// Test round-trip conversion
	originalBootstrap := []string{
		testPeer1Full,
		testPeer2Full,
	}

	// Convert bootstrap strings to peers
	peers, errors := BootstrapIntoPeers(originalBootstrap)
	if len(errors) > 0 {
		t.Errorf("Unexpected errors during bootstrap to peers conversion: %v", errors)
	}

	// Convert peers back to bootstrap strings
	convertedBootstrap, errors := PeersIntoBootstrap(peers)
	if len(errors) > 0 {
		t.Errorf("Unexpected errors during peers to bootstrap conversion: %v", errors)
	}

	// Verify round-trip conversion
	if len(convertedBootstrap) != len(originalBootstrap) {
		t.Errorf("Expected %d bootstrap peers after round-trip, got %d", len(originalBootstrap), len(convertedBootstrap))
	}

	for i, original := range originalBootstrap {
		if i >= len(convertedBootstrap) {
			t.Errorf("Expected bootstrap peer at index %d but got none", i)
			continue
		}
		if convertedBootstrap[i] != original {
			t.Errorf("Expected bootstrap peer %s, got %s", original, convertedBootstrap[i])
		}
	}
}

func TestConnectToPeers(t *testing.T) {
	t.Run("nil node should panic", func(t *testing.T) {
		ctx := context.Background()
		peers := []client.PeerInfo{
			{
				Addresses: []string{testPeer1Addr},
				ID:        testPeer1ID,
			},
		}

		// This should panic with nil node
		defer func() {
			if r := recover(); r == nil {
				t.Errorf("Expected function to panic with nil node, but it didn't")
			}
		}()

		peerString, errors := PeersIntoBootstrap(peers)
		require.Len(t, errors, 0)

		_ = connectToPeers(&ctx, nil, peerString)
	})

	t.Run("empty peers list", func(t *testing.T) {
		ctx := context.Background()
		peers := []string{}

		// This should not panic even with nil node since there are no peers to connect to
		err := connectToPeers(&ctx, nil, peers)

		require.NoError(t, err)
	})

	t.Run("connect to valid peers", func(t *testing.T) {
		ctx := context.Background()

		// Start a test Defra node
		testConfig := NewDefaultConfig()
		testNode, err := StartDefraInstanceWithTestConfig(t, testConfig, &MockSchemaApplierThatSucceeds{})
		if err != nil {
			t.Fatalf("Failed to start test Defra node: %v", err)
		}
		defer func() { _ = testNode.Close(ctx) }()

		// Create some valid peer info (these will fail to connect since they're not real peers, but should not panic)
		peers := []client.PeerInfo{
			{
				Addresses: []string{testPeer1Addr},
				ID:        testPeer1ID,
			},
			{
				Addresses: []string{testPeer2Addr},
				ID:        testPeer2ID,
			},
		}
		peerStrings, errors := PeersIntoBootstrap(peers)
		if len(errors) > 0 {
			t.Errorf("Errors translating peers into bootstrap format: %v", errors)
		}

		// This should not panic and should return connection errors (since these are fake peers)
		err = connectToPeers(&ctx, testNode, peerStrings)
		require.Error(t, err)
	})

	t.Run("connect to empty peers list with real node", func(t *testing.T) {
		ctx := context.Background()

		// Start a test Defra node
		testConfig := NewDefaultConfig()
		testNode, err := StartDefraInstanceWithTestConfig(t, testConfig, &MockSchemaApplierThatSucceeds{})
		if err != nil {
			t.Fatalf("Failed to start test Defra node: %v", err)
		}
		defer func() { _ = testNode.Close(ctx) }()

		peers := []string{}

		// This should not panic and should return no errors
		err = connectToPeers(&ctx, testNode, peers)
		require.NoError(t, err)
	})

	t.Run("connect multiple nodes to each other", func(t *testing.T) {
		ctx := context.Background()

		// Start first Defra node with a specific listen address
		testConfig1 := NewDefaultConfig()
		testConfig1.DefraDB.P2P.ListenAddr = "/ip4/127.0.0.1/tcp/9171"
		node1, err := StartDefraInstanceWithTestConfig(t, testConfig1, &MockSchemaApplierThatSucceeds{})
		if err != nil {
			t.Fatalf("Failed to start first Defra node: %v", err)
		}
		defer func() { _ = node1.Close(ctx) }()

		// Start second Defra node with a different listen address
		testConfig2 := NewDefaultConfig()
		testConfig2.DefraDB.P2P.ListenAddr = "/ip4/127.0.0.1/tcp/9172"
		node2, err := StartDefraInstanceWithTestConfig(t, testConfig2, &MockSchemaApplierThatSucceeds{})
		if err != nil {
			t.Fatalf("Failed to start second Defra node: %v", err)
		}
		defer func() { _ = node2.Close(ctx) }()

		// Get the peer info from node1 to connect node2 to it
		node1PeerInfo, err := node1.DB.PeerInfo(ctx)
		require.NoError(t, err)

		// Now connect node2 to node1 using our connectToPeers function
		node1Peers, errs := PeersIntoBootstrap([]client.PeerInfo{{ID: node1.PeerID(), Addresses: node1PeerInfo}})
		require.Empty(t, errs)
		err = connectToPeers(&ctx, node2, node1Peers)
		require.NoError(t, err)

		// Test connecting node1 to node2 as well (bidirectional connection)
		node2PeerInfo, err := node2.DB.PeerInfo(ctx)
		require.NoError(t, err)

		node2Peers, errs := PeersIntoBootstrap([]client.PeerInfo{{ID: node2.PeerID(), Addresses: node2PeerInfo}})
		require.Empty(t, errs)
		err = connectToPeers(&ctx, node1, node2Peers)
		require.NoError(t, err)
	})
}

func TestDropInvalidPeers(t *testing.T) {
	logger.InitConsoleOnly(false)
	got := dropInvalidPeers([]string{
		testPeer1Full,
		strings.TrimPrefix(testPeer1Full, "04."),
		"/ip4/10.0.0.1/tcp/9171/p2p/12D3KooWHKLTdcAAYyemqPmenzkJ3tco9G7K7hXjAxqLbp424C3g",
		testPeer2Full,
	})
	require.Equal(t, []string{testPeer1Full, testPeer2Full}, got)
}
