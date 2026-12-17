package server

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shinzonetwork/shinzo-generator-client/config"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/chains/evm"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/constants"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/logger"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/snapshot"
	"github.com/shinzonetwork/shinzo-generator-client/pkg/testutils"
	"github.com/sourcenetwork/defradb/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	logger.InitConsoleOnly(true)
}

type mockHealthChecker struct {
	healthy       bool
	currentBlock  int64
	lastProcessed time.Time
	reorgBlock    int64
	reorgDepth    int64
	reorgOccurred bool
	p2pInfo       *P2PInfo
	p2pErr        error
	defraReg      DefraPKRegistration
	peerReg       PeerIDRegistration
	signErr       error
	sourceChain   string
	sourceChainID uint64
}

func (m *mockHealthChecker) IsHealthy() bool                 { return m.healthy }
func (m *mockHealthChecker) GetCurrentBlock() int64          { return m.currentBlock }
func (m *mockHealthChecker) GetLastProcessedTime() time.Time { return m.lastProcessed }
func (m *mockHealthChecker) GetLastReorg() (int64, int64, bool) {
	return m.reorgBlock, m.reorgDepth, m.reorgOccurred
}
func (m *mockHealthChecker) GetPeerInfo() (*P2PInfo, error) { return m.p2pInfo, m.p2pErr }
func (m *mockHealthChecker) GetSourceChainInfo() (string, uint64) {
	return m.sourceChain, m.sourceChainID
}

func (m *mockHealthChecker) SignRegistrationMessage(_ string) (DefraPKRegistration, error) {
	return m.defraReg, m.signErr
}

func (m *mockHealthChecker) SignMessages(_ string) (DefraPKRegistration, PeerIDRegistration, error) {
	return m.defraReg, m.peerReg, m.signErr
}

type testSignFailedError struct{}

var (
	errP2P             = errors.New("p2p error")    //nolint:err113
	errQueryFailed     = errors.New("query failed") //nolint:err113
	testDefraPublicKey = "0x0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	testDefraSignedMsg = "0xsigned-pk"
	testIndexerPeerID  = "12D3KooWTestPeer"
)

func (testSignFailedError) Error() string { return "sign failed" }

// --- NewHealthServer ---

func TestNewHealthServer(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(8080, nil, "http://localhost:9181")
	assert.NotNil(t, hs)
	assert.NotNil(t, hs.mux)
	assert.NotNil(t, hs.server)
	assert.Equal(t, ":8080", hs.server.Addr)
}

// --- SetSnapshotter ---

func TestSetSnapshotter(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	s := &snapshot.Snapshotter{}
	hs.SetSnapshotter(s)
	assert.Equal(t, s, hs.snapshotter)
}

// --- healthHandler ---

func TestHealthHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/health", nil)
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestHealthHandler_HTMLResponse(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "text/html")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
}

func TestHealthHandler_JSONResponse_NilIndexer(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "healthy", resp.Status)
	// Compared against the config var so the test holds with or without
	// build-time ldflags injection.
	assert.Equal(t, config.Version, resp.Version)
}

func TestHealthHandler_JSONResponse_HealthyIndexer(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  100,
		lastProcessed: time.Now(),
		p2pInfo:       &P2PInfo{Enabled: true},
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "healthy", resp.Status)
	assert.Equal(t, int64(100), resp.CurrentBlock)
}

func TestHealthHandler_JSONResponse_UnhealthyIndexer(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       false,
		currentBlock:  50,
		lastProcessed: time.Now(),
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "unhealthy", resp.Status)
}

func TestHealthHandler_JSONResponse_LastReorg(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  110,
		lastProcessed: time.Now(),
		reorgBlock:    101,
		reorgDepth:    5,
		reorgOccurred: true,
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.LastReorg)
	assert.Equal(t, int64(101), resp.LastReorg.Block)
	assert.Equal(t, int64(5), resp.LastReorg.Depth)
}

func TestHealthHandler_JSONResponse_NoReorgOmitsField(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  110,
		lastProcessed: time.Now(),
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	assert.NotContains(t, rec.Body.String(), "last_reorg")
}

func TestHealthHandler_JSONResponse_ZeroDepthReorgPresent(t *testing.T) {
	t.Parallel()
	// A stop-on-reorg detection resolves no fork point, so depth is 0: the
	// field must still be present, distinguishing it from "no reorg".
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  110,
		lastProcessed: time.Now(),
		reorgBlock:    101,
		reorgOccurred: true,
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Accept", "application/json")
	hs.healthHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.LastReorg)
	assert.Equal(t, int64(101), resp.LastReorg.Block)
	assert.Equal(t, int64(0), resp.LastReorg.Depth)
}

func TestHealthHandler_DefaultJSON_NoAcceptHeader(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	hs.healthHandler(rec, req)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "healthy", resp.Status)
}

// --- registrationHandler ---

func TestRegistrationHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/registration", nil)
	hs.registrationHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestRegistrationHandler_NilIndexer(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestRegistrationHandler_StaleLastProcessed(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  100,
		lastProcessed: time.Now().Add(-10 * time.Minute), // 10 minutes ago
		p2pInfo:       &P2PInfo{Enabled: false},
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "not ready", resp.Status)
}

func TestRegistrationHandler_ZeroLastProcessed(t *testing.T) {
	t.Parallel()
	// Zero time should NOT trigger "not ready" (time.Since(zero) > 5min is true but IsZero check protects)
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  0,
		lastProcessed: time.Time{}, // zero value
		p2pInfo:       &P2PInfo{Enabled: false},
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestRegistrationHandler_P2PError(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  100,
		lastProcessed: time.Now(),
		p2pErr:        errP2P,
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestRegistrationHandler_WithSignedRegistration(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  42,
		lastProcessed: time.Now(),
		p2pInfo: &P2PInfo{
			Enabled:  true,
			Self:     &PeerInfo{ID: testIndexerPeerID, Addresses: []string{"/ip4/0.0.0.0/tcp/9171"}},
			PeerInfo: []PeerInfo{{ID: "peer1"}},
		},
		defraReg: DefraPKRegistration{
			PublicKey:   testDefraPublicKey,
			SignedPKMsg: testDefraSignedMsg,
		},
		sourceChain:   "ethereum",
		sourceChainID: 1,
	}

	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	req.Host = "192.0.2.1:8080"
	hs.registrationHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Registration)
	require.True(t, resp.Registration.Enabled)
	assert.Equal(t, testDefraPublicKey, resp.Registration.DefraPKRegistration.PublicKey)
	assert.NotEmpty(t, resp.Registration.DID)
	assert.Equal(t, "/ip4/192.0.2.1/tcp/9171/p2p/"+testIndexerPeerID, resp.Registration.ConnectionString)
	assert.Equal(t, "ethereum", resp.Registration.SourceChain)
	assert.Equal(t, uint64(1), resp.Registration.SourceChainID)
	assert.Equal(t, config.Version, resp.Version)
	assert.NotContains(t, rec.Body.String(), "peer_id_registration")
}

func TestRegistrationHandler_SignError(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  1,
		lastProcessed: time.Now(),
		p2pInfo:       &P2PInfo{Enabled: true, PeerInfo: []PeerInfo{{ID: "peer1"}}},
		signErr:       testSignFailedError{},
	}

	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp HealthResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Registration)
	require.False(t, resp.Registration.Enabled)
}

func TestRegistrationHandler_DefraDBDisconnected(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		healthy:       true,
		currentBlock:  100,
		lastProcessed: time.Now(),
		p2pInfo:       &P2PInfo{Enabled: false},
	}

	var probes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		_, _ = w.Write([]byte(`not defradb`))
	}))
	defer srv.Close()

	hs := NewHealthServer(0, mock, srv.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration", nil)
	hs.registrationHandler(rec, req)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, int64(1), probes.Load(), "one request should probe DefraDB once")
}

// --- registrationAppHandler ---

func TestRegistrationAppHandler_NilIndexer(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration-app", nil)
	hs.registrationAppHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestRegistrationAppHandler_SignError(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		signErr: testSignFailedError{},
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration-app", nil)
	hs.registrationAppHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestRegistrationAppHandler_Redirect(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		defraReg: DefraPKRegistration{PublicKey: testDefraPublicKey, SignedPKMsg: "signed123"},
		p2pInfo: &P2PInfo{
			Self: &PeerInfo{
				ID:        testIndexerPeerID,
				Addresses: []string{"/ip4/0.0.0.0/tcp/9171"},
			},
		},
		sourceChain:   "ethereum",
		sourceChainID: 1,
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/registration-app", nil)
	req.Host = "35.239.160.177:8080"
	req.Header.Set("X-Forwarded-Host", "indexer.example.com")
	hs.registrationAppHandler(rec, req)
	assert.Equal(t, http.StatusTemporaryRedirect, rec.Code)

	redirectURL, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "https", redirectURL.Scheme)
	assert.Equal(t, "app.shinzo.network", redirectURL.Host)
	assert.Equal(t, "/participate/generator/register", redirectURL.Path)
	assert.Equal(t, url.Values{"node": {"http://indexer.example.com"}}, redirectURL.Query())
}

func TestDeriveNodeOrigin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		want    string
	}{
		{name: "public IPv4 with port", host: "35.239.160.177:8080", want: "http://35.239.160.177:8080"},
		{name: "forwarded host and proto", host: "10.0.0.5:8080", headers: map[string]string{"X-Forwarded-Host": "gen.example.com", "X-Forwarded-Proto": "https"}, want: "https://gen.example.com"},
		{name: "localhost", host: "localhost:8080", want: ""},
		{name: "private IPv4", host: "192.168.1.10:8080", want: ""},
		{name: "loopback", host: "127.0.0.1:8080", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/registration-app", nil)
			req.Host = tc.host
			for key, value := range tc.headers {
				req.Header.Set(key, value)
			}
			assert.Equal(t, tc.want, deriveNodeOrigin(req))
		})
	}
}

// --- metricsHandler ---

func TestMetricsHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/metrics", nil)
	hs.metricsHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestMetricsHandler_NilIndexer(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	hs.metricsHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp MetricsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(0), resp.CurrentBlock)
	assert.Equal(t, config.Version, resp.Version)
}

func TestMetricsHandler_WithIndexer(t *testing.T) {
	t.Parallel()
	mock := &mockHealthChecker{
		currentBlock:  200,
		lastProcessed: time.Now(),
	}
	hs := NewHealthServer(0, mock, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	hs.metricsHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp MetricsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, int64(200), resp.CurrentBlock)
}

// --- rootHandler ---

func TestRootHandler_RootPath(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	hs.rootHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "Shinzo Network Indexer", resp["service"])
	// The root endpoint must report the injected generator version, never a
	// hardcoded constant.
	assert.Equal(t, config.Version, resp["version"])
}

func TestRootHandler_EndpointsIncludesCollections(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	hs.rootHandler(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	endpoints, ok := resp["endpoints"].([]any)
	require.True(t, ok, "endpoints should be a slice")

	var foundCollection, foundCollections bool
	for _, ep := range endpoints {
		s, ok := ep.(string)
		require.True(t, ok)
		if strings.Contains(s, "/api/v1/schema/{name}") {
			foundCollection = true
		}
		if strings.Contains(s, "/api/v1/schema/collections") {
			foundCollections = true
		}
	}
	assert.True(t, foundCollection, "endpoints should include /api/v1/schema/{name}")
	assert.True(t, foundCollections, "endpoints should include /api/v1/schema/collections")
}

func TestRootHandler_NotFound(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/nonexistent", nil)
	hs.rootHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// --- snapshotsListHandler ---

func TestSnapshotsListHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestSnapshotsListHandler_NilSnapshotter(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSnapshotsListHandler_EmptyList(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, float64(0), resp["count"])
}

// --- snapshotDownloadHandler ---

func TestSnapshotDownloadHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/test.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestSnapshotDownloadHandler_NilSnapshotter(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/test.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSnapshotDownloadHandler_EmptyFilename(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/", nil)
	hs.snapshotDownloadHandler(rec, req)
	// Should delegate to list handler
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestSnapshotDownloadHandler_FileNotFound(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/nonexistent.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSnapshotDownloadHandler_FileFound(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	// Create a file matching snapshot naming
	testFile := filepath.Join(tempDir, "snapshot_0_100.kvsnap.gz")
	_ = os.WriteFile(testFile, []byte("test snapshot data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/snapshot_0_100.kvsnap.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/gzip", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Header().Get("Content-Disposition"), "snapshot_0_100.kvsnap.gz")
}

// --- snapshotImportHandler ---

func TestSnapshotImportHandler_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/import", nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestSnapshotImportHandler_NilDefraNode(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import", nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

// snapshotImportHandler tests that require defraNode are tested via integration tests

// --- checkDefraDB ---

func TestCheckDefraDB_EmptyURL(t *testing.T) {
	t.Parallel()
	hs := &HealthServer{defraURL: ""}
	assert.True(t, hs.checkDefraDB())
}

func TestCheckDefraDB_ProbeResponse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		body   string
		expect bool
	}{
		{"data", http.StatusOK, `{"data":{"__schema":{"queryType":{"name":"Query"}}}}`, true},
		{"errors only", http.StatusOK, `{"errors":[{"message":"Cannot query field"}]}`, true},
		{"errors and data", http.StatusOK, `{"errors":[{"message":"collection not found"}],"data":null}`, true},
		{"status ignored", http.StatusInternalServerError, `{"data":null}`, true},
		{"json without graphql keys", http.StatusOK, `{"status":"ok"}`, false},
		{"not json", http.StatusOK, `Healthy`, false},
		{"json array", http.StatusOK, `[]`, false},
		{"empty body", http.StatusOK, ``, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			hs := &HealthServer{defraURL: srv.URL}
			assert.Equal(t, tc.expect, hs.checkDefraDB())
		})
	}
}

// The path and query are spelled out so a change to the constants fails this test.
func TestCheckDefraDB_ProbeRequest(t *testing.T) {
	t.Parallel()

	type probe struct{ method, path, body string }

	got := make(chan probe, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- probe{r.Method, r.URL.Path, string(body)}
		_, _ = w.Write([]byte(`{"data":null}`))
	}))
	defer srv.Close()

	hs := &HealthServer{defraURL: srv.URL}
	assert.True(t, hs.checkDefraDB())

	var req probe
	select {
	case req = <-got:
	default:
		t.Fatal("no request reached the server")
	}
	assert.Equal(t, http.MethodPost, req.method)
	assert.Equal(t, "/api/v0/graphql", req.path)
	assert.JSONEq(t, `{"query":"{ __schema { queryType { name } } }"}`, req.body)
}

func TestCheckDefraDB_Unreachable(t *testing.T) {
	t.Parallel()
	// Bind then close so the port has no listener.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	hs := &HealthServer{defraURL: "http://" + addr}
	assert.False(t, hs.checkDefraDB())
}

func TestDefraQueryURL(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"0.0.0.0:9181":              "http://127.0.0.1:9181/api/v0/graphql",
		"[::]:9181":                 "http://127.0.0.1:9181/api/v0/graphql",
		":1234":                     "http://127.0.0.1:1234/api/v0/graphql",
		"localhost:9181":            "http://localhost:9181/api/v0/graphql",
		"http://localhost:9181":     "http://localhost:9181/api/v0/graphql",
		"https://defra.example.com": "https://defra.example.com/api/v0/graphql",
		"http://proxy:8080/defra":   "http://proxy:8080/defra/api/v0/graphql",
		"http://localhost:9181/":    "http://localhost:9181/api/v0/graphql",
	}
	for addr, want := range cases {
		assert.Equal(t, want, defraQueryURL(addr), addr)
	}
}

// --- normalizeHex ---

func TestNormalizeHex(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected string
	}{
		{"", ""},
		{"0xabc", "0xabc"},
		{"0Xabc", "0xabc"},
		{"abc", "0xabc"},
		{"0x", "0x"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.expected, normalizeHex(tt.input))
		})
	}
}

// --- getHealthStatusPageHTML ---

func TestGetHealthStatusPageHTML_FromDisk(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	// The file exists at pkg/server/health_status_page.html relative to project root
	// When tests run from pkg/server/, it should find it
	html := hs.getHealthStatusPageHTML()
	assert.NotEmpty(t, html)
}

func TestGetHealthStatusPageHTML_EmbeddedFallback(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	originalWd, _ := os.Getwd()
	defer func() {
		_ = os.Chdir(originalWd)
	}()
	_ = os.Chdir(tempDir)

	hs := NewHealthServer(0, nil, "")
	hs.healthStatusPagePath = "/nonexistent/path.html"
	html := hs.getHealthStatusPageHTML()
	assert.NotEmpty(t, html)
}

// --- Start / Stop ---

func TestStartStop(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	// Use port 0 for auto-assignment
	hs.server.Addr = ":0"

	// Start in background
	errCh := make(chan error, 1)
	go func() {
		errCh <- hs.Start()
	}()

	// Give it time to start
	time.Sleep(50 * time.Millisecond)

	// Stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := hs.Stop(ctx)
	assert.NoError(t, err)

	// Start should have returned http.ErrServerClosed
	startErr := <-errCh
	assert.Equal(t, http.ErrServerClosed, startErr)
}

// --- SetDefraNode ---

func TestSetDefraNode(t *testing.T) {
	t.Parallel()
	hs := NewHealthServer(0, nil, "")
	assert.Nil(t, hs.defraNode)
	n := &node.Node{}
	hs.SetDefraNode(n)
	assert.Equal(t, n, hs.defraNode)
}

// --- snapshotsListHandler with defraNode (QuerySnapshotSignatures error path) ---

func TestSnapshotsListHandler_WithDefraNode_QueryError(t *testing.T) {
	t.Parallel()
	// When defraNode is set but the signature query fails, the handler should
	// log the error and still return the snapshot list without signatures.
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "snapshot_0_100.kvsnap.gz")
	_ = os.WriteFile(testFile, []byte("data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)
	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)
	hs.defraNode = &node.Node{}
	hs.querySnapshotSigsFn = func(_ context.Context, _ *node.Node, _ string) (map[string]*snapshot.SnapshotSignatureData, error) {
		return nil, errors.New("simulated query error")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, float64(1), resp["count"])
}

// --- snapshotDownloadHandler edge cases ---

func TestSnapshotDownloadHandler_FileDeletedBeforeOpen(t *testing.T) {
	t.Parallel()
	// Simulate a file that exists during GetSnapshotPath but is deleted before os.Open
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "snapshot_0_50.kvsnap.gz")
	_ = os.WriteFile(testFile, []byte("data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)
	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	// Delete the file after snapshotter has seen it but before the handler opens it
	_ = os.Remove(testFile)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/snapshot_0_50.kvsnap.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	// GetSnapshotPath does os.Stat which will fail since file is deleted,
	// so this will return 404 (not found)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSnapshotDownloadHandler_FileOpenError(t *testing.T) {
	t.Parallel()
	// Create a file, then make it unreadable to trigger os.Open error
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "snapshot_0_50.kvsnap.gz")
	_ = os.WriteFile(testFile, []byte("data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)
	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	// Make file unreadable (os.Open will fail with permission denied)
	_ = os.Chmod(testFile, 0o000)
	defer func() { _ = os.Chmod(testFile, 0o600) }() // restore for cleanup

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots/snapshot_0_50.kvsnap.gz", nil)
	hs.snapshotDownloadHandler(rec, req)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "Failed to open file")
}

// --- snapshotImportHandler extended coverage ---

func TestSnapshotImportHandler_NilSnapshotter(t *testing.T) {
	t.Parallel()
	// defraNode is set but snapshotter is nil
	hs := NewHealthServer(0, nil, "")
	hs.defraNode = &node.Node{}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import", nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "Snapshots not enabled")
}

func TestSnapshotImportHandler_MissingFileParam(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.defraNode = &node.Node{}
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import", nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "Missing 'file' query parameter")
}

func TestSnapshotImportHandler_FileNotFound(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.defraNode = &node.Node{}
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import?file=nonexistent.kvsnap.gz", nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "Snapshot not found")
}

// writeTestKVSnapshot creates a minimal .kvsnap.gz file with a valid header for testing.
func writeTestKVSnapshot(t *testing.T, dir string, start, end int64) string {
	t.Helper()
	filename := fmt.Sprintf("snapshot_%d_%d.kvsnap.gz", start, end)
	path := filepath.Join(dir, filename)

	f, err := os.Create(filepath.Clean(path))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	gw := gzip.NewWriter(f)

	header := map[string]any{
		"magic":       constants.HeaderMagicValue,
		"version":     1,
		"start_block": start,
		"end_block":   end,
		"created_at":  time.Now().Format(time.RFC3339),
	}
	headerBytes, err := json.Marshal(header)
	require.NoError(t, err)

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(headerBytes))) //nolint:gosec
	_, _ = gw.Write(lenBuf[:])
	_, _ = gw.Write(headerBytes)

	require.NoError(t, gw.Close())
	return filename
}

func TestSnapshotImportHandler_ImportError(t *testing.T) {
	t.Parallel()
	// Create a valid-looking snapshot file but defraNode.DB is nil,
	// so ImportKV will panic when calling defraNode.DB.ImportRawKVs.
	// We catch the panic to verify the handler reaches the ImportKV call.
	tempDir := t.TempDir()
	filename := writeTestKVSnapshot(t, tempDir, 0, 100)
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.defraNode = &node.Node{}
	hs.collections = evm.NewCollectionNames(testNetwork)
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import?file="+filename, nil)
	// ImportKV panics because defraNode.DB is nil — this proves we reach the import call
	assert.Panics(t, func() {
		hs.snapshotImportHandler(rec, req)
	})
}

// failWriter is a ResponseWriter whose Write always returns an error after the headers are sent.
type failWriter struct {
	header http.Header
	code   int
}

// errSimulatedWrite is the error returned by failWriter.Write to simulate a write failure.
var errSimulatedWrite = errors.New("simulated write error") //nolint:gochecknoglobals

func (f *failWriter) Header() http.Header         { return f.header }
func (f *failWriter) WriteHeader(statusCode int)  { f.code = statusCode }
func (f *failWriter) Write(_ []byte) (int, error) { return 0, errSimulatedWrite }

func TestSnapshotDownloadHandler_CopyError(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "snapshot_0_100.kvsnap.gz")
	_ = os.WriteFile(testFile, []byte("test snapshot data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)

	fw := &failWriter{header: make(http.Header)}
	req := httptest.NewRequest(http.MethodGet, "/snapshots/snapshot_0_100.kvsnap.gz", nil)
	hs.snapshotDownloadHandler(fw, req)
	// The handler should have attempted to copy, and the write error is logged internally.
	// We just verify the handler doesn't panic and sets the expected headers.
	assert.Equal(t, "application/gzip", fw.header.Get("Content-Type"))
}

func TestSnapshotImportHandler_InvalidGzipFile(t *testing.T) {
	t.Parallel()
	// Create a file that exists but is not valid gzip — ImportKV returns error
	tempDir := t.TempDir()
	filename := "snapshot_0_50.kvsnap.gz"
	testFile := filepath.Join(tempDir, filename)
	_ = os.WriteFile(testFile, []byte("not gzip data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.defraNode = &node.Node{}
	hs.collections = evm.NewCollectionNames(testNetwork)
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import?file="+filename, nil)
	hs.snapshotImportHandler(rec, req)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "gzip")
}

// --- snapshotsListHandler with files (covers loop body) ---

func TestSnapshotsListHandler_WithFiles(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	// Create snapshot files matching naming convention
	_ = os.WriteFile(filepath.Join(tempDir, "snapshot_0_100.kvsnap.gz"), []byte("data1"), 0o600)
	_ = os.WriteFile(filepath.Join(tempDir, "snapshot_100_200.kvsnap.gz"), []byte("data2"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)
	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)
	// No defraNode → sigs map stays nil, loop still executes

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, float64(2), resp["count"])
	snapshots := resp["snapshots"].([]any)
	assert.Len(t, snapshots, 2)
	// All entries should be unsigned (no defraNode)
	for _, snap := range snapshots {
		entry := snap.(map[string]any)
		assert.False(t, entry["signed"].(bool))
	}
}

// --- snapshotsListHandler with query error (covers L379-381 warn log) ---

func TestSnapshotsListHandler_QuerySigError(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tempDir, "snapshot_0_50.kvsnap.gz"), []byte("data"), 0o600)

	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)
	hs := NewHealthServer(0, nil, "")
	hs.SetSnapshotter(s)
	hs.defraNode = &node.Node{} // non-nil so the query branch is entered
	hs.querySnapshotSigsFn = func(_ context.Context, _ *node.Node, _ string) (map[string]*snapshot.SnapshotSignatureData, error) {
		return nil, fmt.Errorf("query snapshots: %w", errQueryFailed)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/snapshots", nil)
	hs.snapshotsListHandler(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, float64(1), resp["count"])
}

// --- snapshotImportHandler success path (covers L489-493) ---

func TestSnapshotImportHandler_Success(t *testing.T) {
	t.Parallel()
	td := testutils.SetupTestDefraDB(t, evm.NewCollectionNames(evm.DefaultCollectionPrefix))
	defraNode := td.Node

	tempDir := t.TempDir()
	filename := writeTestKVSnapshot(t, tempDir, 0, 100)
	s := snapshot.New(&config.SnapshotConfig{Dir: tempDir}, nil, nil)

	hs := NewHealthServer(0, nil, "")
	hs.defraNode = defraNode
	hs.collections = evm.NewCollectionNames(testNetwork)
	hs.SetSnapshotter(s)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/snapshots/import?file="+filename, nil)
	hs.snapshotImportHandler(rec, req)

	// The snapshot holds a header and no KV pairs, so the import writes nothing
	// and the handler rebuilds the indexes of hs.collections.
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "ok", resp["status"])
}
