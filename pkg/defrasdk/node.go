// Package defrasdk keeps the generator's call shapes (Go DefraDB's client types
// and options) on top of defradb-go-sdk, whose methods take and return JSON.
package defrasdk

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	sdk "github.com/sourcenetwork/defradb-go-sdk"
	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/node"
)

// Node is a defradb.rs node configured with Go DefraDB's node options.
// Set the exported fields before Start.
type Node struct {
	// DB is the started node's database, nil until Start.
	DB *DB
	// APIURL is the API server's address, set by Start.
	APIURL string
	// ReplicationFilter decides which documents the node replicates.
	ReplicationFilter ReplicationFilter
	// PincHubs are the pinc hubs (`<id>@<ip:port>`) the node joins.
	PincHubs []string
	// StoreFileSize is the store's value log file size in bytes, 0 for the default.
	StoreFileSize int64

	opts   *options.NodeOptions
	peerID string
	server *http.Server
}

// New is a node with Go DefraDB's default options and opts applied.
func New(_ context.Context, opts ...options.Enumerable[options.NodeOptions]) (*Node, error) {
	resolved := node.DefaultNodeOptions()
	applyOptions(&resolved, opts...)
	return &Node{opts: &resolved}, nil
}

// Options are the node's resolved options.
func (n *Node) Options() *options.NodeOptions {
	return n.opts
}

// PeerID is the node's pinc peer id, empty before Start or without P2P.
func (n *Node) PeerID() string {
	return n.peerID
}

// Start opens the node and, unless the options disable the API, serves
// GraphQL on their HTTP address and sets APIURL.
func (n *Node) Start(ctx context.Context) error {
	o := n.opts
	if o.NodeACP.IsEnabled && !o.DB.Identity.HasValue() {
		return client.ErrCanNotStartNACWithoutIdentity
	}
	if o.DocumentACP.DocumentACPType == options.NodeRemoteDocumentACPType {
		return errNotSupported("remote document ACP")
	}
	if !o.DisableAPI && o.HTTP.TLSCertPath != "" {
		return errNotSupported("TLS on the API")
	}
	ids := &identities{}
	init := sdk.NodeInitOptions{
		DBPath:                  n.storePath(),
		StoreFileSize:           n.StoreFileSize,
		StoreEncryptionKey:      o.Store.BadgerEncryptionKey,
		SearchableEncryptionKey: o.DB.SearchableEncryptionKey,
		EnableNodeACP:           o.NodeACP.IsEnabled,
		EnableDevelopment:       o.EnableDevelopment,
		DisableSigning:          !o.DB.EnableSigning || !o.DB.Identity.HasValue(),
	}
	init.InMemory = init.DBPath == ""
	if o.DB.MaxTxnRetries.HasValue() {
		init.MaxTransactionRetries = o.DB.MaxTxnRetries.Value()
	}
	if o.DB.ChunkSize.HasValue() {
		init.ChunkSize = o.DB.ChunkSize.Value()
	}
	if o.DB.Identity.HasValue() {
		self, err := ids.get(o.DB.Identity.Value())
		if err != nil {
			return err
		}
		init.Identity = self
	}
	if o.DisableP2P || len(o.P2P.ListenAddresses) == 0 {
		init.DisableP2P = true
	} else {
		init.ListeningAddresses = listenAddress(o.P2P.ListenAddresses[0])
		init.Peers = strings.Join(o.P2P.BootstrapPeers, ",")
		init.PincHubs = strings.Join(n.PincHubs, ",")
		init.P2PPrivateKey = o.P2P.PrivateKey
		init.EnablePubSub = o.P2P.EnablePubSub
		init.EnableRelay = o.P2P.EnableRelay
	}
	if n.ReplicationFilter != nil {
		init.ReplicationFilter = replicationFilter(n.ReplicationFilter)
	}

	native, err := sdk.NewNode(&init)
	if err != nil {
		ids.free()
		return wrapErr("start", err)
	}
	db, err := openDB(native, ids)
	if err != nil {
		_ = native.Close()
		ids.free()
		return err
	}
	n.DB = db
	if addrs, err := db.peerAddresses(); err == nil && len(addrs) > 0 {
		if id, _, ok := strings.Cut(addrs[0], "@"); ok {
			n.peerID = id
		}
	}
	if o.DisableAPI {
		return nil
	}
	if err := n.startAPI(); err != nil {
		_ = n.Close(ctx)
		n.DB = nil
		return err
	}
	return nil
}

// startAPI serves the GraphQL handler on the options' HTTP address.
func (n *Node) startAPI() error {
	h := n.opts.HTTP
	listener, err := net.Listen("tcp", h.Address)
	if err != nil {
		return fmt.Errorf("defra: api listener: %w", err)
	}
	n.server = &http.Server{
		Handler:           n.DB.Handler(),
		ReadTimeout:       h.ReadTimeout,
		ReadHeaderTimeout: apiReadHeaderTimeout,
		WriteTimeout:      h.WriteTimeout,
		IdleTimeout:       h.IdleTimeout,
	}
	go func() {
		if err := n.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("defra: api server stopped", "err", err)
		}
	}()
	n.APIURL = "http://" + listener.Addr().String()
	return nil
}

// apiReadHeaderTimeout bounds how long a client may take to send request headers.
const apiReadHeaderTimeout = 10 * time.Second

func (n *Node) storePath() string {
	o := n.opts.Store
	if o.Path == "" || o.BadgerInMemory || o.Store == options.NodeMemoryStore {
		return ""
	}
	return o.Path
}

// Close stops the API server and closes the node.
func (n *Node) Close(ctx context.Context) error {
	var err error
	if n.server != nil {
		err = n.server.Shutdown(ctx)
	}
	if n.DB != nil {
		err = errors.Join(err, n.DB.Close())
	}
	return err
}

// listenAddress is the `ip:port` the pinc endpoint binds for a multiaddr
// like /ip4/0.0.0.0/tcp/9171; any other address is kept.
func listenAddress(addr string) string {
	parts := strings.Split(addr, "/")
	if len(parts) < 5 || parts[0] != "" || (parts[3] != "tcp" && parts[3] != "udp") {
		return addr
	}
	switch parts[1] {
	case "ip4", "ip6", "dns", "dns4", "dns6":
		return net.JoinHostPort(parts[2], parts[4])
	default:
		return addr
	}
}

// identities caches one SDK identity per DID, so each key is imported once
// per node.
type identities struct {
	byDID map[string]*sdk.Identity
}

// get is id as an SDK identity. Only secp256k1 keys import: the SDK's
// private key import takes no key type, and Shinzo's identities are secp256k1.
func (ids *identities) get(id identity.Identity) (*sdk.Identity, error) {
	if h, ok := ids.byDID[id.DID()]; ok {
		return h, nil
	}
	full, ok := id.(identity.FullIdentity)
	if !ok || full.PrivateKey() == nil {
		return nil, fmt.Errorf("defra: identity %s: %w", id.DID(), identity.ErrPrivateKeyNotAvailable)
	}
	key := full.PrivateKey()
	if key.Type() != crypto.KeyTypeSecp256k1 {
		return nil, errNotSupported("identity of key type " + string(key.Type()))
	}
	// IdentityFromPrivateKey never reads its receiver, so it runs before a node exists.
	h, err := (*sdk.Node)(nil).IdentityFromPrivateKey(hex.EncodeToString(key.Raw()))
	if err != nil {
		return nil, wrapErr("identity", err)
	}
	if ids.byDID == nil {
		ids.byDID = map[string]*sdk.Identity{}
	}
	ids.byDID[id.DID()] = h
	return h, nil
}

func (ids *identities) free() {
	for did, h := range ids.byDID {
		h.Free()
		delete(ids.byDID, did)
	}
}
