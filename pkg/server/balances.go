package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	codecsig "github.com/shinzonetwork/shinzo-evidence-codec/sig"
	"github.com/shinzonetwork/shinzo-evidence-codec/statement"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
)

const (
	// maxBalanceAccounts is the most accounts one balances request may name, so a caller reads a larger set over
	// several requests. On Solana the node reads them with the token's mint in one getMultipleAccounts call, which
	// takes at most 100 accounts. On Tron it reads them in one simulated call, two calls per account, and that is not
	// a size every node finishes within its CPU time limit: a public Tron node stopped a 100-account read at that
	// limit. Such a read is answered 422, and the caller splits it.
	maxBalanceAccounts = 99
	// maxBalanceOwners is the most owners one balances request may name. On Solana the node looks up each owner's
	// token accounts in a call of its own, one after another, before the read, so the cap bounds how much of
	// balancesTimeout the lookups take. 16 lookups timed on api.mainnet-beta.solana.com took 0.22 to 0.30 s each; ten
	// at 0.30 s take 3 s of the 10 s. A provider whose lookups take more than 1 s would leave the read no time.
	maxBalanceOwners = 10
	// maxBalancesRequestBytes caps a balances request's body, with room for indentation around maxBalanceAccounts
	// accounts and maxBalanceOwners owners.
	maxBalancesRequestBytes = 16 << 10
	// balancesTimeout bounds the node calls behind one balances request.
	balancesTimeout = 10 * time.Second
	// maxConcurrentBalancesRequests is how many balances requests are answered at once, the same as state requests.
	// Each costs two calls on the operator's node (on Tron the read and its block, on Solana the mint and accounts
	// read and its slot's block) and on Solana one more per owner, and a request over the limit is refused with 503
	// so that the caller retries instead of waiting behind others.
	maxConcurrentBalancesRequests = 4
)

// BalancesRead reads a listed token at the node's newest final block: its supply, the accounts with authority over
// it, and the balances of accounts and, on Solana, of owners' token accounts, as a balance statement.
type BalancesRead func(ctx context.Context, token string, accounts, owners []string) (statement.Balances, error)

// StatementSign signs an encoded statement with the node's key and returns the public key and the signature, as a
// block attestation carries them.
type StatementSign func(ctx context.Context, statement []byte) (signer, signature string, err error)

type balancesRequest struct {
	Token    string   `json:"token"`
	Accounts []string `json:"accounts"`
	Owners   []string `json:"owners"`
}

// balancesResponse is a signed balance statement, in the fields of a block attestation: the encoded statement in
// hex, and the node's signature over it.
type balancesResponse struct {
	Statement     string `json:"statement"`
	SignatureType string `json:"signatureType"`
	Signer        string `json:"signer"`
	Signature     string `json:"signature"`
}

// EnableBalancesEndpoint registers the authenticated endpoint that answers a read of a listed token's balances with a
// balance statement the node signs, so that a host can check which generator made the read.
func (hs *HealthServer) EnableBalancesEndpoint(read BalancesRead, sign StatementSign, auth Authenticator) {
	hs.mux.HandleFunc("POST /api/v1/balances", authMiddleware(auth, balancesHandler(read, sign), slog.Default()))
}

// balancesHandler answers {token, accounts, owners} with the read as a signed balance statement. A malformed request,
// or one naming more than maxBalanceAccounts accounts or maxBalanceOwners owners, or an address twice in either list,
// is refused without asking the node, and one arriving while maxConcurrentBalancesRequests are being answered is
// refused with 503. A token the config does not list, an account or owner not written as the chain's statements write
// addresses, an account that cannot hold the token, or owners on a chain without token accounts, is answered with 400.
// A read the node stops at its CPU time limit, or whose owners' accounts are more than one call reads, is answered
// with 422, so the caller can split it. Any other node error, or no answer within balancesTimeout, is answered with
// 502.
func balancesHandler(read BalancesRead, sign StatementSign) http.HandlerFunc {
	answering := make(chan struct{}, maxConcurrentBalancesRequests)
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBalancesRequestBytes)
		var req balancesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validBalancesRequest(req) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(
				"the body must be {token, accounts, owners}: up to %d accounts and %d owners, none named twice",
				maxBalanceAccounts, maxBalanceOwners))
			return
		}
		select {
		case answering <- struct{}{}:
			defer func() { <-answering }()
		default:
			writeJSONError(w, http.StatusServiceUnavailable, "busy", "too many balances requests at once, retry later")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), balancesTimeout)
		defer cancel()
		balances, err := read(ctx, req.Token, req.Accounts, req.Owners)
		switch {
		case errors.Is(err, chains.ErrUnlistedToken), errors.Is(err, chains.ErrInvalidAccount),
			errors.Is(err, chains.ErrNotTokenAccount), errors.Is(err, chains.ErrOwnersUnsupported):
			writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		case errors.Is(err, chains.ErrCPUTimeout):
			writeJSONError(w, http.StatusUnprocessableEntity, "cpu_timeout", err.Error())
			return
		case errors.Is(err, chains.ErrTooManyAccounts):
			writeJSONError(w, http.StatusUnprocessableEntity, "too_many_accounts", err.Error())
			return
		case err != nil:
			logger.Sugar.Warnf("Cannot read %d accounts and %d owners of token %s: %v", len(req.Accounts), len(req.Owners), req.Token, err)
			writeJSONError(w, http.StatusBadGateway, "node_error", err.Error())
			return
		}
		encoded, err := balances.Encode()
		if err != nil {
			logger.Sugar.Errorf("Cannot encode the read of token %s: %v", req.Token, err)
			writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		signer, signature, err := sign(ctx, encoded)
		if err != nil {
			logger.Sugar.Errorf("Cannot sign the read of token %s: %v", req.Token, err)
			writeJSONError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		w.Header().Set("Content-Type", constants.ContentTypeJSON)
		_ = json.NewEncoder(w).Encode(balancesResponse{
			Statement:     hex.EncodeToString(encoded),
			SignatureType: codecsig.TypeES256K,
			Signer:        signer,
			Signature:     signature,
		})
	}
}

// validBalancesRequest reports whether req names up to maxBalanceAccounts accounts and maxBalanceOwners owners, none of
// them twice in its list.
func validBalancesRequest(req balancesRequest) bool {
	return len(req.Accounts) <= maxBalanceAccounts && len(req.Owners) <= maxBalanceOwners &&
		!repeats(req.Accounts) && !repeats(req.Owners)
}

// repeats reports whether an address appears twice in addresses.
func repeats(addresses []string) bool {
	sorted := slices.Sorted(slices.Values(addresses))
	return len(slices.Compact(sorted)) != len(sorted)
}
