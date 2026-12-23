package defrasdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	sdk "github.com/sourcenetwork/defradb-go-sdk"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
)

// Collection is one version of a collection: Go DefraDB's client.Collection.
// Methods the generator does not call return ErrNotSupported.
type Collection struct {
	st      target
	version client.CollectionVersion
}

var _ client.Collection = (*Collection)(nil)

// Name is the collection's name.
func (c *Collection) Name() string { return c.version.Name }

// Version is the collection version this handle reads and writes.
func (c *Collection) Version() client.CollectionVersion { return c.version }

// VersionID is the collection version's ID.
func (c *Collection) VersionID() string { return c.version.VersionID }

// CollectionID is the ID every version of the collection shares.
func (c *Collection) CollectionID() string { return c.version.CollectionID }

func (c *Collection) options() sdk.CollectionOptions {
	return sdk.CollectionOptions{Name: c.Name()}
}

// AddDocument adds doc, which must not exist yet, and sets its saved DocID.
func (c *Collection) AddDocument(
	ctx context.Context,
	doc *client.Document,
	opts ...options.Enumerable[options.AddDocumentOptions],
) error {
	return c.AddManyDocuments(ctx, []*client.Document{doc}, opts...)
}

// AddManyDocuments adds docs in one request, none of which may exist yet.
func (c *Collection) AddManyDocuments(
	_ context.Context,
	docs []*client.Document,
	opts ...options.Enumerable[options.AddDocumentOptions],
) error {
	o := newOptions(opts...)
	if o.Identity.HasValue() || o.EnableSigning.HasValue() {
		return errNotSupported("AddManyDocuments with an identity or signing choice")
	}
	inputs := make([]json.RawMessage, len(docs))
	for i, doc := range docs {
		raw, err := doc.ToJSONPatch()
		if err != nil {
			return err
		}
		inputs[i] = raw
	}
	docsJSON, err := json.Marshal(inputs)
	if err != nil {
		return err
	}
	fields := strings.Join(o.EncryptedFields, ",")
	var raw string
	if c.hasJSONField() {
		// The add call writes documents as GraphQL text, which refuses JSON keys
		// like "content-type". A save without a _docID is an add too, just slower.
		raw, err = c.st.SaveDocuments(string(docsJSON), o.EncryptDoc, fields, c.options(), nil)
	} else {
		raw, err = c.st.AddDocument(string(docsJSON), o.EncryptDoc, fields, c.options(), nil)
	}
	if err != nil {
		return wrapErr("add_"+c.Name(), err)
	}
	ids, err := decode[[]string](raw, "add_"+c.Name())
	if err != nil {
		return err
	}
	if len(ids) != len(docs) {
		return fmt.Errorf("defra: add_%s: %d documents added, %d returned", c.Name(), len(docs), len(ids))
	}
	for i, id := range ids {
		docID, err := client.NewDocIDFromString(id)
		if err != nil {
			return err
		}
		client.ApplySavedDocumentID(docs[i], docID)
		docs[i].Clean()
	}
	return nil
}

func (c *Collection) hasJSONField() bool {
	return slices.ContainsFunc(c.version.Fields, func(f client.CollectionFieldDescription) bool {
		return f.Kind == client.FieldKind_NILLABLE_JSON || f.Kind == client.FieldKind_JSON
	})
}

// UpdateDocument writes doc's changed values over the document its DocID
// names. A DocID that names no document is client.ErrDocumentNotFoundOrNotAuthorized.
func (c *Collection) UpdateDocument(
	_ context.Context,
	doc *client.Document,
	opts ...options.Enumerable[options.UpdateDocumentOptions],
) error {
	o := newOptions(opts...)
	if o.Identity.HasValue() || o.EnableSigning.HasValue() {
		return errNotSupported("UpdateDocument with an identity or signing choice")
	}
	input, err := doc.ToJSONPatch()
	if err != nil {
		return err
	}
	name := c.Name()
	request := fmt.Sprintf(
		`mutation($input: %sMutationInputArg) { update_%s(docID: %q, input: $input) { _docID } }`,
		name, name, doc.ID().String(),
	)
	variables, err := json.Marshal(map[string]any{"input": json.RawMessage(input)})
	if err != nil {
		return err
	}
	res := exec(c.st, request, "", string(variables), nil)
	if len(res.GQL.Errors) > 0 {
		return res.GQL.Errors[0]
	}
	if len(docIDs(res.GQL.Data, "update_"+name)) == 0 {
		return client.ErrDocumentNotFoundOrNotAuthorized
	}
	doc.Clean()
	return nil
}

// SaveDocument adds doc, or updates it when it exists.
func (c *Collection) SaveDocument(
	_ context.Context,
	doc *client.Document,
	opts ...options.Enumerable[options.SaveDocumentOptions],
) error {
	o := newOptions(opts...)
	if o.Identity.HasValue() || o.EnableSigning.HasValue() {
		return errNotSupported("SaveDocument with an identity or signing choice")
	}
	value, err := doc.ToMap()
	if err != nil {
		return err
	}
	if doc.ID().IsValid() {
		value["_docID"] = doc.ID().String()
	} else {
		delete(value, "_docID")
	}
	docsJSON, err := json.Marshal([]map[string]any{value})
	if err != nil {
		return err
	}
	raw, err := c.st.SaveDocuments(string(docsJSON), o.EncryptDoc, strings.Join(o.EncryptedFields, ","), c.options(), nil)
	if err != nil {
		return wrapErr("save_documents", err)
	}
	saved, err := decode[[]string](raw, "save_documents")
	if err != nil {
		return err
	}
	if len(saved) > 0 {
		docID, err := client.NewDocIDFromString(saved[0])
		if err != nil {
			return err
		}
		client.ApplySavedDocumentID(doc, docID)
	}
	doc.Clean()
	return nil
}

// GetDocument is the document docID names, with its scalar fields.
func (c *Collection) GetDocument(
	ctx context.Context,
	docID client.DocID,
	opts ...options.Enumerable[options.GetDocumentOptions],
) (*client.Document, error) {
	o := newOptions(opts...)
	if o.Identity.HasValue() {
		return nil, errNotSupported("GetDocument with an identity")
	}
	var fields []string
	for _, field := range c.version.Fields {
		if field.Kind.IsObject() || strings.HasPrefix(field.Name, "_") {
			continue
		}
		fields = append(fields, field.Name)
	}
	args := fmt.Sprintf(`docID: %q`, docID.String())
	if o.ShowDeleted {
		args += ", showDeleted: true"
	}
	request := fmt.Sprintf(`query { %s(%s) { _docID %s } }`, c.Name(), args, strings.Join(fields, " "))
	res := exec(c.st, request, "", "", nil)
	if len(res.GQL.Errors) > 0 {
		return nil, res.GQL.Errors[0]
	}
	data, _ := res.GQL.Data.(map[string]any)
	rows, _ := data[c.Name()].([]map[string]any)
	if len(rows) == 0 {
		return nil, client.ErrDocumentNotFoundOrNotAuthorized
	}
	row := rows[0]
	delete(row, "_docID")
	raw, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	doc, err := client.NewDocWithID(ctx, docID, c.version)
	if err != nil {
		return nil, err
	}
	if err := doc.SetWithJSON(ctx, raw); err != nil {
		return nil, err
	}
	doc.Clean()
	return doc, nil
}

// DeleteDocument deletes the document docID names, replicating the
// deletion. A DocID that names no document is false and
// client.ErrDocumentNotFoundOrNotAuthorized.
func (c *Collection) DeleteDocument(
	_ context.Context,
	docID client.DocID,
	opts ...options.Enumerable[options.DeleteDocumentOptions],
) (bool, error) {
	o := newOptions(opts...)
	if o.Identity.HasValue() || o.EnableSigning.HasValue() {
		return false, errNotSupported("DeleteDocument with an identity or signing choice")
	}
	name := c.Name()
	request := fmt.Sprintf(`mutation { delete_%s(docID: %q) { _docID } }`, name, docID.String())
	res := exec(c.st, request, "", "", nil)
	if len(res.GQL.Errors) > 0 {
		return false, res.GQL.Errors[0]
	}
	if len(docIDs(res.GQL.Data, "delete_"+name)) == 0 {
		return false, client.ErrDocumentNotFoundOrNotAuthorized
	}
	return true, nil
}

// purgeChunkSize is how many documents one purge removes. A larger one holds
// its ownership scans open longer and keeps losing to concurrent writes.
const purgeChunkSize = 128

// PurgeByDocIDs removes docIDs from the node; nothing is replicated. It
// commits a chunk at a time, so an error can leave earlier chunks purged and
// a retry skips them. The Rust node always removes their history too, unless
// the collection is branchable, so pruneHistory has no effect.
func (c *Collection) PurgeByDocIDs(
	ctx context.Context,
	ids []client.DocID,
	_ bool,
	_ ...options.Enumerable[options.TruncateCollectionOptions],
) error {
	for chunk := range slices.Chunk(ids, purgeChunkSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		names := make([]string, len(chunk))
		for i, id := range chunk {
			names[i] = id.String()
		}
		if _, err := c.st.PurgeDocuments(names, c.options(), nil); err != nil {
			return wrapErr("purge_documents", err)
		}
	}
	return nil
}

// Truncate removes every document of the collection from the node, or with
// a Filter only the documents it matches.
func (c *Collection) Truncate(_ context.Context, opts ...options.Enumerable[options.TruncateCollectionOptions]) error {
	o := newOptions(opts...)
	if o.Filter == nil {
		_, err := c.st.TruncateCollection(c.options(), nil)
		return wrapErr("truncate", err)
	}
	filter, ok := o.Filter.(string)
	if !ok {
		raw, err := json.Marshal(o.Filter)
		if err != nil {
			return err
		}
		filter = string(raw)
	}
	_, err := c.st.TruncateCollectionFilter(filter, c.options(), nil)
	return wrapErr("truncate", err)
}

// ExistsDocument is not used by the generator.
func (c *Collection) ExistsDocument(
	context.Context, client.DocID, ...options.Enumerable[options.ExistsDocumentOptions],
) (bool, error) {
	return false, errNotSupported("ExistsDocument")
}

// UpdateDocumentsWithFilter is not used by the generator.
func (c *Collection) UpdateDocumentsWithFilter(
	context.Context, any, string, ...options.Enumerable[options.UpdateDocumentsWithFilterOptions],
) (*client.UpdateResult, error) {
	return nil, errNotSupported("UpdateDocumentsWithFilter")
}

// DeleteDocumentsWithFilter deletes the documents filter matches.
func (c *Collection) DeleteDocumentsWithFilter(
	_ context.Context,
	filter any,
	opts ...options.Enumerable[options.DeleteDocumentsWithFilterOptions],
) (*client.DeleteResult, error) {
	o := newOptions(opts...)
	if o.Identity.HasValue() || o.EnableSigning.HasValue() {
		return nil, errNotSupported("DeleteDocumentsWithFilter with an identity or signing choice")
	}
	if text, ok := filter.(string); ok {
		if err := json.Unmarshal([]byte(text), &filter); err != nil {
			return nil, fmt.Errorf("defra: delete filter: %w", err)
		}
	}
	name := c.Name()
	request := fmt.Sprintf(`mutation($filter: %sFilterArg) { delete_%s(filter: $filter) { _docID } }`, name, name)
	variables, err := json.Marshal(map[string]any{"filter": filter})
	if err != nil {
		return nil, err
	}
	res := exec(c.st, request, "", string(variables), nil)
	if len(res.GQL.Errors) > 0 {
		return nil, res.GQL.Errors[0]
	}
	ids := docIDs(res.GQL.Data, "delete_"+name)
	return &client.DeleteResult{Count: int64(len(ids)), DocIDs: ids}, nil
}

// NewIndex is not used by the generator.
func (c *Collection) NewIndex(
	context.Context, client.NewIndexRequest, ...options.Enumerable[options.NewCollectionIndexOptions],
) (client.IndexDescription, error) {
	return client.IndexDescription{}, errNotSupported("NewIndex")
}

// DeleteIndex is not used by the generator.
func (c *Collection) DeleteIndex(context.Context, string, ...options.Enumerable[options.DeleteCollectionIndexOptions]) error {
	return errNotSupported("DeleteIndex")
}

// ListIndexes is the collection's indexes.
func (c *Collection) ListIndexes(
	_ context.Context,
	_ ...options.Enumerable[options.ListCollectionIndexesOptions],
) ([]client.ListIndexesResult, error) {
	raw, err := c.st.ListIndexes(c.options(), nil)
	if err != nil {
		return nil, wrapErr("list_indexes", err)
	}
	return decode[[]client.ListIndexesResult](raw, "list_indexes")
}

// NewEncryptedIndex is not used by the generator.
func (c *Collection) NewEncryptedIndex(
	context.Context, client.EncryptedIndexDescription, ...options.Enumerable[options.NewEncryptedIndexOptions],
) (client.EncryptedIndexDescription, error) {
	return client.EncryptedIndexDescription{}, errNotSupported("NewEncryptedIndex")
}

// DeleteEncryptedIndex is not used by the generator.
func (c *Collection) DeleteEncryptedIndex(
	context.Context, string, ...options.Enumerable[options.DeleteEncryptedIndexOptions],
) error {
	return errNotSupported("DeleteEncryptedIndex")
}

// ListEncryptedIndexes is not used by the generator.
func (c *Collection) ListEncryptedIndexes(
	context.Context, ...options.Enumerable[options.ListCollectionEncryptedIndexesOptions],
) ([]client.EncryptedIndexDescription, error) {
	return nil, errNotSupported("ListEncryptedIndexes")
}

// docIDs is the `_docID` of each row data[key] holds.
func docIDs(data any, key string) []string {
	m, _ := data.(map[string]any)
	rows, _ := m[key].([]map[string]any)
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if id, ok := row["_docID"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}
