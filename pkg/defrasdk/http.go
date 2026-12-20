package defrasdk

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	sdk "github.com/sourcenetwork/defradb-go-sdk"
	acpIdentity "github.com/sourcenetwork/defradb/acp/identity"
)

// GraphQLPath is where Handler serves GraphQL, the path Go DefraDB used.
const GraphQLPath = "/api/v0/graphql"

// healthPath answers 200 while the server runs, as Go DefraDB's did.
const healthPath = "/health-check"

// maxRequestBytes bounds a GraphQL request body.
const maxRequestBytes = 16 << 20

// Handler serves GraphQL over HTTP the way Go DefraDB's API did for plain
// requests: GET with query parameters or POST with a JSON body, answered as
// a GraphQL JSON response. A bearer token in Authorization runs the request
// as its identity. Subscriptions over SSE are refused.
func (d *DB) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(healthPath, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, "Healthy")
	})
	mux.HandleFunc(GraphQLPath, d.serveGraphQL)
	return mux
}

type graphQLRequest struct {
	Query         string          `json:"query"`
	OperationName string          `json:"operationName"`
	Variables     json.RawMessage `json:"variables"`
}

func (d *DB) serveGraphQL(w http.ResponseWriter, r *http.Request) {
	var req graphQLRequest
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("query") != "":
		q := r.URL.Query()
		req = graphQLRequest{Query: q.Get("query"), OperationName: q.Get("operationName")}
		if v := q.Get("variables"); v != "" {
			req.Variables = json.RawMessage(v)
		}
	case r.Method == http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes))
		if err == nil {
			err = json.Unmarshal(body, &req)
		}
		if err != nil {
			writeGQLError(w, http.StatusBadRequest, err)
			return
		}
	default:
		writeGQLError(w, http.StatusBadRequest, errors.New("missing request"))
		return
	}
	if isSubscription(req.Query) {
		writeGQLError(w, http.StatusNotAcceptable, errors.New("subscriptions are not served over HTTP"))
		return
	}

	id, status, err := d.bearerIdentity(r)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if id != nil {
		defer id.Free()
	}

	variables := ""
	if len(req.Variables) > 0 && string(req.Variables) != "null" {
		variables = string(req.Variables)
	}
	raw, err := d.native.ExecuteQuery(req.Query, req.OperationName, variables, id)
	if err != nil {
		writeGQLError(w, http.StatusOK, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, raw)
}

// bearerIdentity is the identity of the request's verified bearer token, nil
// without one. The caller frees it.
func (d *DB) bearerIdentity(r *http.Request) (*sdk.Identity, int, error) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		return nil, 0, nil
	}
	ident, err := acpIdentity.FromToken([]byte(token))
	if err == nil {
		err = acpIdentity.VerifyAuthToken(ident, strings.ToLower(r.Host))
	}
	if err != nil {
		return nil, http.StatusForbidden, errors.New(authRejectionReason(err))
	}
	id, err := d.native.IdentityFromBearerToken(ident.DID(), token)
	if err != nil {
		return nil, http.StatusForbidden, errors.New("invalid auth token")
	}
	return id, 0, nil
}

// authRejectionReason is the 403 body Go DefraDB sent for a token error.
// Callers may branch on it, so the strings stay as they were.
func authRejectionReason(err error) string {
	switch {
	case errors.Is(err, acpIdentity.ErrMissingKeyType),
		errors.Is(err, acpIdentity.ErrInvalidKeyTypeClaimType):
		return "auth token is missing or has an invalid key type claim"
	case errors.Is(err, acpIdentity.ErrInvalidSubject):
		return "auth token subject is not a valid public key"
	case errors.Is(err, acpIdentity.ErrTokenExpired):
		return "auth token has expired"
	case errors.Is(err, acpIdentity.ErrTokenNotYetValid):
		return "auth token is not yet valid"
	case errors.Is(err, acpIdentity.ErrMissingAudience):
		return "auth token is missing the audience claim"
	case errors.Is(err, acpIdentity.ErrAudienceMismatch):
		return "auth token audience does not match the request host"
	default:
		return "invalid auth token"
	}
}

func writeGQLError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"errors": []map[string]string{{"message": err.Error()}}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
