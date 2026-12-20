package defradb

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	node "github.com/shinzonetwork/shinzo-generator-client/pkg/defrasdk"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/sourcenetwork/defradb/client"
)

const bootstrapPeerParts = 2 // [peerID, address] split on "@" (pinc `04.<hex>@<ip:port>`)

// pincPeer matches a defradb.rs peer. The 04. tag names its key's kind, a hybrid of Ed25519 and ML-DSA-65.
var pincPeer = regexp.MustCompile(`^04\.[0-9a-f]{64}@[^@]+$`)

// dropInvalidPeers drops, with a warning, the peers that aren't `04.<hex>@<ip:port>`. A libp2p address
// is one of them: the new id can't be derived from the old one.
func dropInvalidPeers(peers []string) []string {
	out := make([]string, 0, len(peers))
	for _, p := range peers {
		if !pincPeer.MatchString(p) {
			logger.Sugar.Warnf("Dropping bootstrap peer %q, want 04.<hex>@<ip:port> with the id the peer now reports", p)
			continue
		}
		out = append(out, p)
	}
	return out
}

// BootstrapIntoPeers converts bootstrap peer strings into DefraDB peer info values.
func BootstrapIntoPeers(configuredBootstrapPeers []string) ([]client.PeerInfo, []error) {
	peers := []client.PeerInfo{}
	errors := []error{}

	for i, peer := range configuredBootstrapPeers {
		parts := strings.Split(peer, "@")
		if len(parts) != bootstrapPeerParts || parts[0] == "" || parts[1] == "" {
			errors = append(errors, fmt.Errorf("peer at index %d is invalid and will be skipped. Given: %v", i, configuredBootstrapPeers))
			continue
		}
		peerID := parts[0]
		address := parts[1]

		peerInfo := client.PeerInfo{
			Addresses: []string{address},
			ID:        peerID,
		}
		peers = append(peers, peerInfo)
	}

	return peers, errors
}

// PeersIntoBootstrap converts DefraDB peer info values into bootstrap peer strings.
func PeersIntoBootstrap(peers []client.PeerInfo) ([]string, []error) {
	bootstrapPeers := []string{}
	errors := []error{}

	for i, peer := range peers {
		if peer.ID == "" {
			errors = append(errors, fmt.Errorf("peer at index %d has empty ID and will be skipped", i))
			continue
		}

		if len(peer.Addresses) == 0 {
			errors = append(errors, fmt.Errorf("peer at index %d has no addresses and will be skipped", i))
			continue
		}

		// Use the first address if multiple addresses are provided
		address := peer.Addresses[0]
		bootstrapPeer := fmt.Sprintf("%s@%s", peer.ID, address)
		bootstrapPeers = append(bootstrapPeers, bootstrapPeer)
	}

	return bootstrapPeers, errors
}

func connectToPeers(ctx *context.Context, defraNode *node.Node, peers []string) error {
	if len(peers) == 0 {
		return nil
	}

	err := defraNode.DB.Connect(*ctx, peers)
	if err != nil {
		return fmt.Errorf("error connecting to peer: %w", err)
	}

	return nil
}
