package defradb

import (
	"testing"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/stretchr/testify/require"
)

// The pinc id the same node reported after the switch from libp2p.
const (
	legacyID  = "12D3KooWHKLTdcAAYyemqPmenzkJ3tco9G7K7hXjAxqLbp424C3g"
	legacyHex = "6f6db8423a0859e87e29b96efa3b328d358b0082bc40153c539584dc758d4f4f"
)

func TestFromLegacyPeer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		desc    string
		addr    string
		want    string
		wantErr error
	}{
		{desc: "ip4 with tcp", addr: "/ip4/35.239.160.177/tcp/9171/p2p/" + legacyID, want: legacyHex + "@35.239.160.177:9171"},
		{desc: "ip6 with tcp", addr: "/ip6/::1/tcp/4001/p2p/" + legacyID, want: legacyHex + "@[::1]:4001"},
		{desc: "no tcp gets the default port", addr: "/ip4/10.0.0.1/p2p/" + legacyID, want: legacyHex + "@10.0.0.1:9171"},
		{desc: "no peer id", addr: "/ip4/10.0.0.1/tcp/9171", wantErr: ErrLegacyPeerNoID},
		{desc: "dns address", addr: "/dns4/gen.example.com/tcp/9171/p2p/" + legacyID, wantErr: ErrLegacyPeerNoIP},
		{desc: "secp256k1 id", addr: "/ip4/10.0.0.1/tcp/9171/p2p/16Uiu2HAmLhLvBoYaoZfaMUKuibM6ac163GwKY74c5kiSLg5KvLpY", wantErr: ErrLegacyPeerKey},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			t.Parallel()
			got, err := fromLegacyPeer(c.addr)
			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}
}

func TestConvertLegacyPeers(t *testing.T) {
	logger.InitConsoleOnly(false)
	got := convertLegacyPeers([]string{
		testPeer1Full,
		"/ip4/10.0.0.1/tcp/9171/p2p/" + legacyID,
		"/ip4/10.0.0.2/tcp/9171",
	})
	require.Equal(t, []string{testPeer1Full, legacyHex + "@10.0.0.1:9171"}, got)
}
