package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shinzonetwork/shinzo-evidence-codec/statement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains"
)

// balancesBody is a balances request body naming n accounts.
func balancesBody(n int) string {
	accounts := make([]string, n)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("%040x", i+1)
	}
	body, _ := json.Marshal(balancesRequest{Token: "a614f803b6fd780986a42c78ec9c7f77e6ded13c", Accounts: accounts})
	return string(body)
}

// ownersBody is a balances request body naming one account and n owners.
func ownersBody(n int) string {
	req := balancesRequest{Token: "a614f803b6fd780986a42c78ec9c7f77e6ded13c", Accounts: []string{fmt.Sprintf("%040x", 1)}}
	for i := range n {
		req.Owners = append(req.Owners, fmt.Sprintf("%040x", i+2))
	}
	body, _ := json.Marshal(req)
	return string(body)
}

// testRead is the read the handler's tests answer with.
func testRead() statement.Balances {
	return statement.Balances{
		Chain:       "tron:728126428",
		Token:       "a614f803b6fd780986a42c78ec9c7f77e6ded13c",
		Number:      88527859,
		Hash:        "0x" + strings.Repeat("ab", 32),
		ParentHash:  "0x" + strings.Repeat("cd", 32),
		Supply:      "1000",
		Authorities: []statement.Authority{{Role: statement.RoleOwner, Address: "0fa695d6b065707cb4e0ef73b751c93347682bf2"}},
		Accounts: []statement.Account{
			{Address: "0000000000000000000000000000000000000001", Balance: "7"},
			{Address: "0000000000000000000000000000000000000002", Balance: "0", Frozen: true},
		},
	}
}

// A well-formed request is answered with the read encoded as a balance statement and the node's signature over that
// encoding, the read given balancesTimeout. A malformed request, one naming more than maxBalanceAccounts accounts or
// maxBalanceOwners owners or an address twice in either list, or a body over maxBalancesRequestBytes is refused without
// reading. A read refused for its token, an account or its owners is answered with 400, one stopped at the node's CPU
// time limit with 422 and cpu_timeout, one with more accounts than a call reads with 422 and too_many_accounts, any
// other read error with 502, and a read that does not encode, or a failed signature, with 500.
func TestBalancesHandler(t *testing.T) {
	t.Parallel()
	// 44 characters, the longest a 32-byte address is in base58.
	widest := make([]string, maxBalanceAccounts+maxBalanceOwners)
	for i := range widest {
		widest[i] = fmt.Sprintf("%044x", i+1)
	}
	largest, err := json.MarshalIndent(balancesRequest{
		Token: testRead().Token, Accounts: widest[:maxBalanceAccounts], Owners: widest[maxBalanceAccounts:],
	}, "", "  ")
	require.NoError(t, err)
	encoded, err := testRead().Encode()
	require.NoError(t, err)
	cases := []struct {
		name       string
		body       string
		readErr    error
		unordered  bool
		signErr    error
		wantStatus int
		wantCode   string
		wantAsked  bool
	}{
		{name: "one account", body: balancesBody(1), wantStatus: http.StatusOK, wantAsked: true},
		{name: "no accounts", body: balancesBody(0), wantStatus: http.StatusOK, wantAsked: true},
		{name: "the most accounts", body: balancesBody(maxBalanceAccounts), wantStatus: http.StatusOK, wantAsked: true},
		{name: "the most owners", body: ownersBody(maxBalanceOwners), wantStatus: http.StatusOK, wantAsked: true},
		{name: "the largest request, indented", body: string(largest), wantStatus: http.StatusOK, wantAsked: true},
		{name: "too many accounts", body: balancesBody(maxBalanceAccounts + 1), wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "too many owners", body: ownersBody(maxBalanceOwners + 1), wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "an account twice", body: `{"token":"t","accounts":["a","b","a"]}`, wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "an owner twice", body: `{"token":"t","accounts":["a"],"owners":["o","p","o"]}`, wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "a body over the cap", body: strings.Repeat(" ", maxBalancesRequestBytes) + balancesBody(1), wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "not JSON", body: "{", wantStatus: http.StatusBadRequest, wantCode: "bad_request"},
		{name: "an unlisted token", body: balancesBody(1), readErr: fmt.Errorf("%w: x", chains.ErrUnlistedToken), wantStatus: http.StatusBadRequest, wantCode: "bad_request", wantAsked: true},
		{name: "an invalid account", body: balancesBody(1), readErr: fmt.Errorf("%w: x", chains.ErrInvalidAccount), wantStatus: http.StatusBadRequest, wantCode: "bad_request", wantAsked: true},
		{name: "an account that cannot hold the token", body: balancesBody(1), readErr: fmt.Errorf("account x: %w", chains.ErrNotTokenAccount), wantStatus: http.StatusBadRequest, wantCode: "bad_request", wantAsked: true},
		{name: "owners on a chain without token accounts", body: ownersBody(1), readErr: chains.ErrOwnersUnsupported, wantStatus: http.StatusBadRequest, wantCode: "bad_request", wantAsked: true},
		{name: "out of CPU time", body: balancesBody(1), readErr: fmt.Errorf("call failed: %w", chains.ErrCPUTimeout), wantStatus: http.StatusUnprocessableEntity, wantCode: "cpu_timeout", wantAsked: true},
		{name: "more accounts than a call reads", body: ownersBody(1), readErr: fmt.Errorf("%w: 100", chains.ErrTooManyAccounts), wantStatus: http.StatusUnprocessableEntity, wantCode: "too_many_accounts", wantAsked: true},
		{name: "the node fails", body: balancesBody(1), readErr: errors.New("connection refused"), wantStatus: http.StatusBadGateway, wantCode: "node_error", wantAsked: true},
		{name: "a read out of order", body: balancesBody(1), unordered: true, wantStatus: http.StatusInternalServerError, wantCode: "internal_error", wantAsked: true},
		{name: "signing fails", body: balancesBody(1), signErr: errors.New("no key"), wantStatus: http.StatusInternalServerError, wantCode: "internal_error", wantAsked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var req balancesRequest
			_ = json.Unmarshal([]byte(tc.body), &req)
			asked := false
			handler := balancesHandler(func(ctx context.Context, token string, accounts, owners []string) (statement.Balances, error) {
				asked = true
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.LessOrEqual(t, time.Until(deadline), balancesTimeout)
				assert.Equal(t, req.Token, token)
				assert.Equal(t, req.Accounts, accounts)
				assert.Equal(t, req.Owners, owners)
				read := testRead()
				if tc.unordered {
					read.Accounts[0], read.Accounts[1] = read.Accounts[1], read.Accounts[0]
				}
				return read, tc.readErr
			}, func(_ context.Context, got []byte) (string, string, error) {
				assert.Equal(t, encoded, got)
				return "02aa", "3045", tc.signErr
			})
			rec := httptest.NewRecorder()

			handler(rec, httptest.NewRequest(http.MethodPost, "/api/v1/balances", strings.NewReader(tc.body)))

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantAsked, asked)
			if tc.wantStatus != http.StatusOK {
				var got errorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				assert.Equal(t, tc.wantCode, got.Code)
				return
			}
			var got balancesResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, balancesResponse{Statement: hex.EncodeToString(encoded), SignatureType: "ES256K", Signer: "02aa", Signature: "3045"}, got)
		})
	}
}

// At most maxConcurrentBalancesRequests requests are answered at once. One more is refused with 503 without reading,
// and is answered again once a request finishes.
func TestBalancesHandler_ConcurrencyLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var asked atomic.Int32
		handler := balancesHandler(func(context.Context, string, []string, []string) (statement.Balances, error) {
			asked.Add(1)
			<-release
			return testRead(), nil
		}, func(context.Context, []byte) (string, string, error) { return "02aa", "3045", nil })
		serve := func() int {
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodPost, "/api/v1/balances", strings.NewReader(balancesBody(1))))
			return rec.Code
		}

		codes := make(chan int, maxConcurrentBalancesRequests)
		for range maxConcurrentBalancesRequests {
			go func() { codes <- serve() }()
		}
		synctest.Wait()
		require.Equal(t, int32(maxConcurrentBalancesRequests), asked.Load())
		assert.Equal(t, http.StatusServiceUnavailable, serve())
		assert.Equal(t, int32(maxConcurrentBalancesRequests), asked.Load())

		close(release)
		for range maxConcurrentBalancesRequests {
			assert.Equal(t, http.StatusOK, <-codes)
		}
		assert.Equal(t, http.StatusOK, serve())
	})
}
