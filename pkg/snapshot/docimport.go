// This file has a twin in shinzo-host-client/pkg/snapshot/docimport.go. Change both.
// defradb.rs BasicImport can't replace them: it reads CAR block backups, not this JSON.

package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
)

// importBatchSize is how many docs go to the node in one AddManyDocuments call.
const importBatchSize = 500

const (
	docIDKey    = "_docID"
	docIDNewKey = "_docIDNew"
)

var (
	// ErrRelationCycle means the payload's collections, or docs of one collection, link to each
	// other in a loop, so none can go first.
	ErrRelationCycle = errors.New("collections link in a cycle")
	// ErrPayloadShape means the payload isn't a backup JSON object of collection arrays.
	ErrPayloadShape = errors.New("payload is not {collection: [docs]}")
)

// importDB is the part of the node's DB the document import uses.
type importDB interface {
	GetCollectionByName(
		ctx context.Context,
		name client.CollectionName,
		opts ...options.Enumerable[options.GetCollectionByNameOptions],
	) (client.Collection, error)
	ExecRequest(
		ctx context.Context,
		request string,
		opts ...options.Enumerable[options.ExecRequestOptions],
	) *client.RequestResult
}

// ImportDocs creates the docs of the backup JSON at path, parent collections first, so every link
// names a doc that already exists and is written with its doc. BasicImport orders collections by
// name and creates a doc whose parent isn't in yet without its link, so docs that differ only by a
// link collide and docIDs drift. It reads the file once per collection and holds only IDs between batches. Docs the
// node already has, from an overlapping or interrupted import, are skipped and not counted.
func ImportDocs(ctx context.Context, db importDB, path string) (int, error) {
	plan, err := planImport(path)
	if err != nil {
		return 0, err
	}
	newIDs := map[string]string{}
	total := 0
	for _, name := range plan.order {
		n, err := importCollection(ctx, db, path, collectionImport{
			Name:        name,
			NewIDs:      newIDs,
			Record:      plan.targets[name],
			SelfParents: plan.selfParents[name],
		})
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// importPlan is the collection order and which collections other docs link to. selfParents holds, by
// collection, the file IDs that docs of the same collection link to, as a Solana inner instruction
// links to its outer one.
type importPlan struct {
	order       []string
	targets     map[string]bool
	selfParents map[string]map[string]bool
}

// planImport indexes every doc ID by collection, then orders collections so each comes after the
// collections its links point into.
func planImport(path string) (*importPlan, error) {
	owner := map[string]string{}
	links := map[string][]string{}
	var names []string
	err := scanDocs(path, func(col string, raw json.RawMessage) error {
		if !slices.Contains(names, col) {
			names = append(names, col)
		}
		fields, err := underscoreFields(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", col, err)
		}
		for key, v := range fields {
			switch {
			case key == docIDKey || key == docIDNewKey:
				owner[v] = col
			case isLinkKey(key):
				links[col] = append(links[col], v)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	deps := map[string]map[string]bool{}
	targets := map[string]bool{}
	selfParents := map[string]map[string]bool{}
	for col, ids := range links {
		for _, id := range ids {
			target, ok := owner[id]
			if !ok {
				continue
			}
			targets[target] = true
			if target == col {
				if selfParents[col] == nil {
					selfParents[col] = map[string]bool{}
				}
				selfParents[col][id] = true
				continue
			}
			if deps[col] == nil {
				deps[col] = map[string]bool{}
			}
			deps[col][target] = true
		}
	}
	order, err := topoOrder(names, deps)
	if err != nil {
		return nil, err
	}
	return &importPlan{order: order, targets: targets, selfParents: selfParents}, nil
}

// topoOrder puts each name after the names it depends on, by name among the ready ones so the order
// is the same every run.
func topoOrder(names []string, deps map[string]map[string]bool) ([]string, error) {
	slices.Sort(names)
	done := map[string]bool{}
	order := make([]string, 0, len(names))
	for len(order) < len(names) {
		progressed := false
		for _, name := range names {
			if done[name] || !allDone(deps[name], done, name) {
				continue
			}
			done[name] = true
			order = append(order, name)
			progressed = true
		}
		if !progressed {
			var left []string
			for _, name := range names {
				if !done[name] {
					left = append(left, name)
				}
			}
			return nil, fmt.Errorf("%s: %w", strings.Join(left, ", "), ErrRelationCycle)
		}
	}
	return order, nil
}

func allDone(deps map[string]bool, done map[string]bool, self string) bool {
	for dep := range deps {
		if dep == self || !done[dep] {
			return false
		}
	}
	return true
}

// collectionImport is what importCollection needs. NewIDs maps file IDs to created IDs, and Record
// says whether this collection's IDs go into it because other docs link to them. SelfParents holds the
// file IDs that docs of this collection link to.
type collectionImport struct {
	Name        string
	NewIDs      map[string]string
	Record      bool
	SelfParents map[string]bool
}

// importCollection creates one collection's docs in batches, pointing their links at created IDs.
func importCollection(ctx context.Context, db importDB, path string, in collectionImport) (int, error) {
	col, err := db.GetCollectionByName(ctx, in.Name)
	if err != nil {
		return 0, fmt.Errorf("get collection %s: %w", in.Name, err)
	}
	var (
		docs    []*client.Document
		fileIDs [][]string
		total   int
	)
	flush := func() error {
		if len(docs) == 0 {
			return nil
		}
		stored, err := storedDocIDs(ctx, db, in.Name, slices.Concat(fileIDs...))
		if err != nil {
			return err
		}
		var (
			newDocs    []*client.Document
			newFileIDs [][]string
		)
		for i, doc := range docs {
			j := slices.IndexFunc(fileIDs[i], func(id string) bool { return stored[id] })
			if j < 0 {
				newDocs = append(newDocs, doc)
				newFileIDs = append(newFileIDs, fileIDs[i])
				continue
			}
			if in.Record {
				for _, id := range fileIDs[i] {
					in.NewIDs[id] = fileIDs[i][j]
				}
			}
		}
		docs, fileIDs = docs[:0], fileIDs[:0]
		if len(newDocs) == 0 {
			return nil
		}
		if err := col.AddManyDocuments(ctx, newDocs); err != nil {
			return fmt.Errorf("add %d %s docs: %w", len(newDocs), in.Name, err)
		}
		total += len(newDocs)
		if in.Record {
			for i, doc := range newDocs {
				for _, id := range newFileIDs[i] {
					in.NewIDs[id] = doc.ID().String()
				}
			}
		}
		return nil
	}
	// A doc waits for a later pass until the parents it links to in its own collection are in.
	var (
		index, queued, waiting int
		done                   = map[int]bool{}
	)
	addDoc := func(name string, raw json.RawMessage) error {
		if name != in.Name {
			return nil
		}
		if len(in.SelfParents) > 0 {
			index++
			if done[index] {
				return nil
			}
			wait, err := waitsForParent(raw, in)
			if err != nil {
				return fmt.Errorf("%s doc: %w", in.Name, err)
			}
			if wait {
				waiting++
				return nil
			}
			done[index] = true
		}
		queued++
		doc, ids, err := newImportDoc(ctx, raw, col.Version(), in.NewIDs)
		if err != nil {
			return fmt.Errorf("%s doc: %w", in.Name, err)
		}
		docs = append(docs, doc)
		fileIDs = append(fileIDs, ids)
		if len(docs) == importBatchSize {
			return flush()
		}
		return nil
	}
	for {
		index, queued, waiting = 0, 0, 0
		if err := scanDocs(path, addDoc); err != nil {
			return total, err
		}
		if err := flush(); err != nil {
			return total, err
		}
		if waiting == 0 {
			return total, nil
		}
		if queued == 0 {
			return total, fmt.Errorf("%d %s docs: %w", waiting, in.Name, ErrRelationCycle)
		}
	}
}

// waitsForParent reports whether a doc links to a doc of its own collection that isn't in yet.
func waitsForParent(raw json.RawMessage, in collectionImport) (bool, error) {
	fields, err := underscoreFields(raw)
	if err != nil {
		return false, err
	}
	for key, target := range fields {
		if isLinkKey(key) && in.SelfParents[target] && in.NewIDs[target] == "" {
			return true, nil
		}
	}
	return false, nil
}

// storedDocIDs returns which of ids the collection already holds. A deleted doc doesn't count: adding it
// again fails the import, so an import with docs missing never passes as complete.
func storedDocIDs(ctx context.Context, db importDB, collection string, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return map[string]bool{}, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	res := db.ExecRequest(ctx, fmt.Sprintf(`query { %s(docID: %s) { %s } }`, collection, list, docIDKey))
	if err := errors.Join(res.GQL.Errors...); err != nil {
		return nil, fmt.Errorf("look up stored %s docs: %w", collection, err)
	}
	raw, err := json.Marshal(res.GQL.Data)
	if err != nil {
		return nil, err
	}
	var data map[string][]map[string]string
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("read stored %s docs: %w", collection, err)
	}
	stored := make(map[string]bool, len(data[collection]))
	for _, doc := range data[collection] {
		stored[doc[docIDKey]] = true
	}
	return stored, nil
}

// newImportDoc builds a doc without its file IDs and with links pointing at created IDs, and
// returns the file IDs it had.
func newImportDoc(ctx context.Context, raw json.RawMessage, version client.CollectionVersion, newIDs map[string]string) (*client.Document, []string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, nil, err
	}
	var ids []string
	for _, key := range []string{docIDKey, docIDNewKey} {
		var id string
		if v, ok := fields[key]; ok && json.Unmarshal(v, &id) == nil && id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
		delete(fields, key)
	}
	for key, v := range fields {
		var target string
		if !isLinkKey(key) || json.Unmarshal(v, &target) != nil {
			continue
		}
		if created, ok := newIDs[target]; ok {
			b, err := json.Marshal(created)
			if err != nil {
				return nil, nil, err
			}
			fields[key] = b
		}
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	doc, err := client.NewDocFromJSON(ctx, b, version)
	if err != nil {
		return nil, nil, err
	}
	return doc, ids, nil
}

// isLinkKey matches a relation's foreign key field, like _blockID.
func isLinkKey(key string) bool {
	return key != docIDKey && key != docIDNewKey && strings.HasPrefix(key, "_") && strings.HasSuffix(key, "ID")
}

// underscoreFields returns a doc's string fields whose names start with _, the IDs and links.
func underscoreFields(raw json.RawMessage) (map[string]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for key, v := range fields {
		var s string
		if strings.HasPrefix(key, "_") && json.Unmarshal(v, &s) == nil {
			out[key] = s
		}
	}
	return out, nil
}

// scanDocs calls fn with every doc of the backup JSON at path, in file order.
func scanDocs(path string, fn func(collection string, doc json.RawMessage) error) error {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("open payload: %w", err)
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(f)
	if err := expectDelim(dec, '{'); err != nil {
		return err
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("read collection name: %w", err)
		}
		col, ok := tok.(string)
		if !ok {
			return fmt.Errorf("collection name %v: %w", tok, ErrPayloadShape)
		}
		if err := expectDelim(dec, '['); err != nil {
			return fmt.Errorf("%s: %w", col, err)
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return fmt.Errorf("read %s doc: %w", col, err)
			}
			if err := fn(col, raw); err != nil {
				return err
			}
		}
		if err := expectDelim(dec, ']'); err != nil {
			return fmt.Errorf("%s: %w", col, err)
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("data after the payload: %w", ErrPayloadShape)
	}
	return nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("read payload: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("got %v, want %v: %w", tok, want, ErrPayloadShape)
	}
	return nil
}
