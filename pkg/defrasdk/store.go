package defrasdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	sdk "github.com/sourcenetwork/defradb-go-sdk"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
)

// DB is a started node's database, with Go DefraDB's method shapes for the
// calls the generator makes.
type DB struct {
	native *sdk.Node
	ids    *identities
	closed sync.Once
	err    error
}

func openDB(native *sdk.Node, ids *identities) (*DB, error) {
	return &DB{native: native, ids: ids}, nil
}

// Close closes the node.
func (d *DB) Close() error {
	d.closed.Do(func() {
		d.err = d.native.Close()
		d.ids.free()
	})
	return d.err
}

// AddCollection adds the collections the GraphQL SDL describes.
func (d *DB) AddCollection(
	_ context.Context,
	sdl string,
	_ ...options.Enumerable[options.AddCollectionOptions],
) ([]client.CollectionVersion, error) {
	raw, err := d.native.AddCollection(stripComments(sdl), nil)
	if err != nil {
		return nil, wrapErr("add_collection", err)
	}
	return decode[[]client.CollectionVersion](raw, "add_collection")
}

// ExecRequest runs a GraphQL request as the node. A subscription's results
// arrive on the result's Subscription channel until ctx ends.
func (d *DB) ExecRequest(
	ctx context.Context,
	request string,
	opts ...options.Enumerable[options.ExecRequestOptions],
) *client.RequestResult {
	o := newOptions(opts...)
	if o.Identity.HasValue() {
		return errResult(errNotSupported("ExecRequest with an identity"))
	}
	if isSubscription(request) {
		return d.subscribe(ctx, request)
	}
	operation := ""
	if o.OperationName.HasValue() {
		operation = o.OperationName.Value()
	}
	variables := ""
	if len(o.Variables) > 0 {
		raw, err := json.Marshal(o.Variables)
		if err != nil {
			return errResult(err)
		}
		variables = string(raw)
	}
	return exec(d.native, request, operation, variables, nil)
}

// target runs calls on the node or inside a transaction: *sdk.Node and
// *sdk.Transaction both satisfy it.
type target interface {
	ExecuteQuery(query, operationName, variables string, identity *sdk.Identity) (string, error)
	DescribeCollection(options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	AddDocument(jsonDocument string, isEncrypted bool, encryptedFields string, options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	SaveDocuments(jsonDocuments string, isEncrypted bool, encryptedFields string, options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	PurgeDocuments(docIDs []string, options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	TruncateCollection(options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	TruncateCollectionFilter(filter string, options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
	ListIndexes(options sdk.CollectionOptions, identity *sdk.Identity) (string, error)
}

func exec(t target, request, operation, variables string, id *sdk.Identity) *client.RequestResult {
	raw, err := t.ExecuteQuery(request, operation, variables, id)
	if err != nil {
		return errResult(wrapErr("exec_request", err))
	}
	return &client.RequestResult{GQL: gqlResult(raw)}
}

// subscribe relays a GraphQL subscription's results until ctx ends.
func (d *DB) subscribe(ctx context.Context, request string) *client.RequestResult {
	out := make(chan client.GQLResult, 100)
	var mu sync.Mutex
	done := false
	id, err := d.native.Subscribe(request, func(raw string) {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		select {
		case out <- gqlResult(raw):
		case <-ctx.Done():
		}
	})
	if err != nil {
		return errResult(wrapErr("subscribe", err))
	}
	go func() {
		<-ctx.Done()
		_ = d.native.Unsubscribe(id)
		mu.Lock()
		done = true
		close(out)
		mu.Unlock()
	}()
	return &client.RequestResult{Subscription: out}
}

// isSubscription reports whether request's first statement is a subscription.
func isSubscription(request string) bool {
	for _, line := range strings.Split(request, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return strings.HasPrefix(line, "subscription")
	}
	return false
}

// gqlResult is the GraphQL response JSON raw holds.
func gqlResult(raw string) client.GQLResult {
	var response struct {
		Data   any `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Extensions *client.GQLExtensions `json:"extensions"`
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&response); err != nil {
		return client.GQLResult{Errors: []error{err}}
	}
	out := client.GQLResult{Data: goShaped(response.Data), Extensions: response.Extensions}
	for _, e := range response.Errors {
		out.Errors = append(out.Errors, fmt.Errorf("%s", e.Message))
	}
	return out
}

// goShaped gives decoded GraphQL data the types Go DefraDB returns: object
// lists as []map[string]any, an integer as int64 (uint64 past its range) and
// any other number as float64.
func goShaped(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			v[k] = goShaped(e)
		}
		return v
	case []any:
		rows := make([]map[string]any, 0, len(v))
		for i, e := range v {
			v[i] = goShaped(e)
			if row, ok := v[i].(map[string]any); ok {
				rows = append(rows, row)
			}
		}
		if len(rows) != len(v) {
			return v
		}
		return rows
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			return n
		}
		f, _ := v.Float64()
		return f
	}
	return v
}

func errResult(err error) *client.RequestResult {
	return &client.RequestResult{GQL: client.GQLResult{Errors: []error{err}}}
}

// stripComments drops whole-line `#` comments from sdl. The library's parser
// can read a comment ending in `word:` as a field.
func stripComments(sdl string) string {
	lines := strings.Split(sdl, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// GetCollectionByName is the active collection named name.
func (d *DB) GetCollectionByName(
	ctx context.Context,
	name client.CollectionName,
	_ ...options.Enumerable[options.GetCollectionByNameOptions],
) (client.Collection, error) {
	found, err := d.GetCollections(ctx, options.GetCollections().SetCollectionName(string(name)))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, client.NewErrCollectionNotFoundForName(string(name))
	}
	return found[0], nil
}

// GetCollections is the collections the options select: active ones unless
// GetInactive, narrowed by name, collection ID and version ID.
func (d *DB) GetCollections(
	_ context.Context,
	opts ...options.Enumerable[options.GetCollectionsOptions],
) ([]client.Collection, error) {
	return getCollections(d.native, opts...)
}

func getCollections(t target, opts ...options.Enumerable[options.GetCollectionsOptions]) ([]client.Collection, error) {
	o := newOptions(opts...)
	raw, err := t.DescribeCollection(sdk.CollectionOptions{GetInactive: true}, nil)
	if err != nil {
		return nil, wrapErr("get_collections", err)
	}
	versions, err := decode[[]client.CollectionVersion](raw, "get_collections")
	if err != nil {
		return nil, err
	}
	inactive := o.GetInactive.HasValue() && o.GetInactive.Value()
	var out []client.Collection
	for _, v := range versions {
		switch {
		case !inactive && !v.IsActive && !o.VersionID.HasValue(),
			o.CollectionName.HasValue() && v.Name != o.CollectionName.Value(),
			o.CollectionID.HasValue() && v.CollectionID != o.CollectionID.Value(),
			o.VersionID.HasValue() && v.VersionID != o.VersionID.Value():
			continue
		}
		out = append(out, &Collection{st: t, version: v})
	}
	return out, nil
}

// PeerInfo is the node's own addresses, without their peer id.
func (d *DB) PeerInfo(_ context.Context, _ ...options.Enumerable[options.PeerInfoOptions]) ([]string, error) {
	full, err := d.peerAddresses()
	if err != nil {
		return nil, err
	}
	for i, addr := range full {
		if _, bare, ok := strings.Cut(addr, "@"); ok {
			full[i] = bare
		}
	}
	return full, nil
}

// peerAddresses is the node's own `<id>@<ip:port>` addresses.
func (d *DB) peerAddresses() ([]string, error) {
	raw, err := d.native.GetP2PInfo(nil)
	if err != nil {
		return nil, wrapErr("peer_info", err)
	}
	return decode[[]string](raw, "peer_info")
}

// ActivePeers is the peers the node is connected to.
func (d *DB) ActivePeers(_ context.Context, _ ...options.Enumerable[options.ActivePeersOptions]) ([]string, error) {
	raw, err := d.native.ListP2PActivePeers(nil)
	if err != nil {
		return nil, wrapErr("active_peers", err)
	}
	return decode[[]string](raw, "active_peers")
}

// Connect dials addresses.
func (d *DB) Connect(_ context.Context, addresses []string, _ ...options.Enumerable[options.ConnectOptions]) error {
	_, err := d.native.ConnectP2PPeers(strings.Join(addresses, ","), nil)
	return wrapErr("connect", err)
}

// AddP2PCollections subscribes the node to the named collections' topics. On
// ErrHubJoinPending they are subscribed and still joining.
func (d *DB) AddP2PCollections(
	_ context.Context,
	collectionNames []string,
	_ ...options.Enumerable[options.AddP2PCollectionsOptions],
) error {
	_, err := d.native.AddP2PCollection(strings.Join(collectionNames, ","), nil)
	return joinPending(wrapErr("add_p2p_collections", err))
}

// decode is raw unmarshalled as T.
func decode[T any](raw string, op string) (T, error) {
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return v, fmt.Errorf("defra: %s: %w", op, err)
	}
	return v, nil
}
