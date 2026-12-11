package defradb

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"

	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
)

// defaultLegacyP2PPort is the port a libp2p multiaddr without /tcp/ gets.
const defaultLegacyP2PPort = "9171"

var (
	// ErrLegacyPeerNoID is returned for a libp2p multiaddr without /p2p/<id>, which pinc cannot dial.
	ErrLegacyPeerNoID = errors.New("libp2p multiaddr has no /p2p/<peerID>")
	// ErrLegacyPeerNoIP is returned for a libp2p multiaddr without an /ip4/ or /ip6/ address.
	ErrLegacyPeerNoIP = errors.New("libp2p multiaddr has no /ip4/ or /ip6/ address")
	// ErrLegacyPeerKey is returned for a libp2p peer id that is not an Ed25519 key.
	ErrLegacyPeerKey = errors.New("libp2p peer id is not an Ed25519 key")
)

// convertLegacyPeers rewrites pre-pinc libp2p multiaddrs to `<hexid>@<ip:port>` so an old config
// keeps working. An entry it cannot convert is dropped with a warning; other entries pass through.
func convertLegacyPeers(peers []string) []string {
	out := make([]string, 0, len(peers))
	for _, p := range peers {
		if !strings.HasPrefix(p, "/") {
			out = append(out, p)
			continue
		}
		converted, err := fromLegacyPeer(p)
		if err != nil {
			logger.Sugar.Warnf("Dropping bootstrap peer %q, want <hexid>@<ip:port>: %v", p, err)
			continue
		}
		logger.Sugar.Warnf("Converted libp2p bootstrap peer %q to %q; put the new form in the config", p, converted)
		out = append(out, converted)
	}
	return out
}

// fromLegacyPeer converts `/ip4/<ip>/tcp/<port>/p2p/<id>` to pinc's `<hexid>@<ip:port>`. A libp2p
// Ed25519 peer id embeds its public key, and the node derives the same key for pinc, so the
// converted id names the same node.
func fromLegacyPeer(addr string) (string, error) {
	m, err := ma.NewMultiaddr(addr)
	if err != nil {
		return "", fmt.Errorf("multiaddr %s: %w", addr, err)
	}
	ip, err := m.ValueForProtocol(ma.P_IP4)
	if err != nil {
		if ip, err = m.ValueForProtocol(ma.P_IP6); err != nil {
			return "", ErrLegacyPeerNoIP
		}
	}
	port, err := m.ValueForProtocol(ma.P_TCP)
	if err != nil {
		port = defaultLegacyP2PPort
	}
	rawID, err := m.ValueForProtocol(ma.P_P2P)
	if err != nil {
		return "", ErrLegacyPeerNoID
	}
	id, err := peer.Decode(rawID)
	if err != nil {
		return "", fmt.Errorf("peer id %s: %w", rawID, err)
	}
	pub, err := id.ExtractPublicKey()
	if err != nil || pub.Type() != libp2pcrypto.Ed25519 {
		return "", fmt.Errorf("peer id %s: %w", rawID, ErrLegacyPeerKey)
	}
	raw, err := pub.Raw()
	if err != nil {
		return "", fmt.Errorf("peer id %s: %w", rawID, err)
	}
	return hex.EncodeToString(raw) + "@" + net.JoinHostPort(ip, port), nil
}
