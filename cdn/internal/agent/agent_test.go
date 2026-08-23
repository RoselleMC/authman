package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifyTicketScopesAndExpiry(t *testing.T) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	valid := signedTestTicket(t, privateKey, TicketClaims{
		Version: 1, NodeID: "node-1", AssetID: "asset-1", DeliveryID: "delivery-1", ExpiresAt: now.Add(5 * time.Minute).Unix(),
	})
	if _, err := VerifyTicket(valid, publicKey, "node-1", "asset-1", now); err != nil {
		t.Fatalf("valid ticket rejected: %v", err)
	}

	tests := []struct {
		name    string
		ticket  string
		nodeID  string
		assetID string
	}{
		{name: "wrong node", ticket: valid, nodeID: "node-2", assetID: "asset-1"},
		{name: "wrong asset", ticket: valid, nodeID: "node-1", assetID: "asset-2"},
		{name: "expired", ticket: signedTestTicket(t, privateKey, TicketClaims{Version: 1, NodeID: "node-1", AssetID: "asset-1", DeliveryID: "delivery-1", ExpiresAt: now.Add(-time.Second).Unix()}), nodeID: "node-1", assetID: "asset-1"},
		{name: "excessive expiry", ticket: signedTestTicket(t, privateKey, TicketClaims{Version: 1, NodeID: "node-1", AssetID: "asset-1", DeliveryID: "delivery-1", ExpiresAt: now.Add(3 * time.Hour).Unix()}), nodeID: "node-1", assetID: "asset-1"},
		{name: "tampered", ticket: "x" + valid[1:], nodeID: "node-1", assetID: "asset-1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := VerifyTicket(test.ticket, publicKey, test.nodeID, test.assetID, now); err == nil {
				t.Fatal("invalid ticket was accepted")
			}
		})
	}
}

func TestParseSingleRange(t *testing.T) {
	tests := []struct {
		raw     string
		start   int64
		length  int64
		partial bool
		invalid bool
	}{
		{raw: "", start: 0, length: 100},
		{raw: "bytes=10-19", start: 10, length: 10, partial: true},
		{raw: "bytes=90-", start: 90, length: 10, partial: true},
		{raw: "bytes=-12", start: 88, length: 12, partial: true},
		{raw: "bytes=90-200", start: 90, length: 10, partial: true},
		{raw: "bytes=100-", invalid: true},
		{raw: "bytes=20-10", invalid: true},
		{raw: "bytes=0-1,4-5", invalid: true},
	}
	for _, test := range tests {
		t.Run(test.raw, func(t *testing.T) {
			start, length, partial, err := parseSingleRange(test.raw, 100)
			if test.invalid {
				if err == nil {
					t.Fatal("invalid range was accepted")
				}
				return
			}
			if err != nil || start != test.start || length != test.length || partial != test.partial {
				t.Fatalf("got (%d, %d, %t, %v), want (%d, %d, %t)", start, length, partial, err, test.start, test.length, test.partial)
			}
		})
	}
}

func TestHealthSeparatesLivenessFromReadiness(t *testing.T) {
	agent := newTestAgent(t, "http://core.invalid")

	health := httptest.NewRecorder()
	agent.handleHealth(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK || !strings.Contains(health.Body.String(), `"ready":false`) {
		t.Fatalf("initial health response = %d %q", health.Code, health.Body.String())
	}

	notReady := httptest.NewRecorder()
	agent.handleReady(notReady, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if notReady.Code != http.StatusServiceUnavailable {
		t.Fatalf("initial readiness status = %d, want 503", notReady.Code)
	}

	agent.mu.Lock()
	agent.authenticated = true
	agent.nodeID = "node-1"
	agent.runtime = defaultRuntimeConfig()
	agent.desiredManifest.Revision = "revision-1"
	agent.state.AppliedRevision = "revision-1"
	agent.lastSyncError = ""
	agent.mu.Unlock()

	ready := httptest.NewRecorder()
	agent.handleReady(ready, httptest.NewRequest(http.MethodHead, "/readyz", nil))
	if ready.Code != http.StatusOK || ready.Body.Len() != 0 {
		t.Fatalf("ready response = %d %q", ready.Code, ready.Body.String())
	}
}

func TestResourcePackHandlerRequiresTicketAndSupportsRange(t *testing.T) {
	agent := newTestAgent(t, "http://core.invalid")
	content := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	hash := sha256.Sum256(content)
	asset := ManifestAsset{ID: "asset-1", Filename: "pack.zip", ContentType: "application/zip", SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(hash[:])}
	if err := os.WriteFile(agent.cachePath(asset.ID), content, 0o640); err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	agent.mu.Lock()
	agent.authenticated = true
	agent.nodeID = "node-1"
	agent.runtime = defaultRuntimeConfig()
	agent.desiredManifest = Manifest{Revision: "revision-1", Assets: []ManifestAsset{asset}}
	agent.state.AppliedRevision = "revision-1"
	agent.state.CachedAssets[asset.ID] = cachedAsset{ID: asset.ID, Filename: asset.Filename, SizeBytes: asset.SizeBytes, SHA256: asset.SHA256}
	agent.verifyKey = publicKey
	if err := agent.saveStateLocked(); err != nil {
		agent.mu.Unlock()
		t.Fatal(err)
	}
	agent.mu.Unlock()

	ticket := signedTestTicket(t, privateKey, TicketClaims{
		Version: 1, NodeID: "node-1", AssetID: asset.ID, DeliveryID: "delivery-1", ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	request := httptest.NewRequest(http.MethodGet, "/resource-packs/asset-1/pack.zip?ticket="+url.QueryEscape(ticket), nil)
	request.Header.Set("Range", "bytes=5-14")
	response := httptest.NewRecorder()
	agent.handleResourcePack(response, request)
	if response.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	if got := response.Body.String(); got != string(content[5:15]) {
		t.Fatalf("body = %q", got)
	}
	if got := response.Header().Get("Content-Range"); got != "bytes 5-14/36" {
		t.Fatalf("Content-Range = %q", got)
	}
	agent.eventMu.Lock()
	pending := append([]queuedDeliveryEvent(nil), agent.pendingEvents...)
	agent.eventMu.Unlock()
	if len(pending) != 2 || pending[0].Event.Status != "started" || pending[1].Event.Status != "progress" || pending[1].Event.BytesDelivered != 10 {
		t.Fatalf("unexpected delivery events: %#v", pending)
	}
	replayRequest := httptest.NewRequest(http.MethodGet, "/resource-packs/asset-1/pack.zip?ticket="+url.QueryEscape(ticket), nil)
	replayResponse := httptest.NewRecorder()
	agent.handleResourcePack(replayResponse, replayRequest)
	if replayResponse.Code != http.StatusOK || replayResponse.Body.String() != string(content) {
		t.Fatalf("range resume status = %d body = %q", replayResponse.Code, replayResponse.Body.String())
	}
	consumedResponse := httptest.NewRecorder()
	agent.handleResourcePack(consumedResponse, httptest.NewRequest(http.MethodGet, "/resource-packs/asset-1/pack.zip?ticket="+url.QueryEscape(ticket), nil))
	if consumedResponse.Code != http.StatusForbidden {
		t.Fatalf("consumed ticket status = %d, want 403", consumedResponse.Code)
	}

	restarted, err := New(agent.config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	restarted.mu.Lock()
	restarted.authenticated = true
	restarted.nodeID = "node-1"
	restarted.runtime = defaultRuntimeConfig()
	restarted.desiredManifest = Manifest{Revision: "revision-1", Assets: []ManifestAsset{asset}}
	restarted.verifyKey = publicKey
	restarted.mu.Unlock()
	restartedReplay := httptest.NewRecorder()
	restarted.handleResourcePack(restartedReplay, httptest.NewRequest(http.MethodGet, "/resource-packs/asset-1/pack.zip?ticket="+url.QueryEscape(ticket), nil))
	if restartedReplay.Code != http.StatusForbidden {
		t.Fatalf("ticket replay after restart status = %d, want 403", restartedReplay.Code)
	}

	badRequest := httptest.NewRequest(http.MethodGet, "/resource-packs/asset-1/pack.zip?ticket=invalid", nil)
	badResponse := httptest.NewRecorder()
	agent.handleResourcePack(badResponse, badRequest)
	if badResponse.Code != http.StatusForbidden {
		t.Fatalf("invalid ticket status = %d", badResponse.Code)
	}
}

func TestDeliveryEventQueueDiscardsRejectedHead(t *testing.T) {
	var requests atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if current == 1 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"cdn.delivery_not_found","message":"not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer core.Close()
	agent := newTestAgent(t, core.URL)
	agent.setAuthenticated(true)
	agent.enqueueEvent(deliveryEvent{DeliveryID: "gone", Status: "completed"})
	agent.enqueueEvent(deliveryEvent{DeliveryID: "current", Status: "started"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		agent.eventLoop(ctx)
		close(done)
	}()
	agent.wakeEvents()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		agent.eventMu.Lock()
		remaining := len(agent.pendingEvents)
		agent.eventMu.Unlock()
		if remaining == 0 && requests.Load() == 2 {
			cancel()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatalf("queue did not advance past rejected event; requests=%d", requests.Load())
}

func TestManifestSyncVerifiesContentAndDeletesRemovedAssets(t *testing.T) {
	content := []byte("persistent resource pack content")
	hash := sha256.Sum256(content)
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var downloads atomic.Int64
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/node/cdn/assets/asset-1" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer node-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		downloads.Add(1)
		_, _ = w.Write(content)
	}))
	defer core.Close()
	agent := newTestAgent(t, core.URL)
	asset := ManifestAsset{
		ID: "asset-1", Filename: "pack.zip", ContentType: "application/zip", SizeBytes: int64(len(content)),
		SHA256: hex.EncodeToString(hash[:]), DownloadPath: "/api/node/cdn/assets/asset-1",
	}
	agent.mu.Lock()
	agent.authenticated = true
	agent.desiredManifest = Manifest{Revision: "revision-1", VerifyKey: base64.RawStdEncoding.EncodeToString(publicKey), Assets: []ManifestAsset{asset}}
	agent.mu.Unlock()
	if err := agent.syncManifest(context.Background()); err != nil {
		t.Fatalf("sync manifest: %v", err)
	}
	if got, err := os.ReadFile(agent.cachePath(asset.ID)); err != nil || string(got) != string(content) {
		t.Fatalf("cached content = %q, err = %v", got, err)
	}
	if err := agent.syncManifest(context.Background()); err != nil {
		t.Fatalf("repeat sync: %v", err)
	}
	if got := downloads.Load(); got != 1 {
		t.Fatalf("unchanged manifest downloaded %d times", got)
	}

	bad := asset
	bad.SHA256 = strings.Repeat("0", 64)
	agent.mu.Lock()
	agent.desiredManifest = Manifest{Revision: "revision-2", VerifyKey: base64.RawStdEncoding.EncodeToString(publicKey), Assets: []ManifestAsset{bad}}
	agent.mu.Unlock()
	if err := agent.syncManifest(context.Background()); err == nil {
		t.Fatal("hash-mismatched manifest unexpectedly succeeded")
	}
	agent.mu.RLock()
	appliedAfterFailure := agent.state.AppliedRevision
	agent.mu.RUnlock()
	if appliedAfterFailure != "revision-1" {
		t.Fatalf("failed sync advanced revision to %q", appliedAfterFailure)
	}

	agent.mu.Lock()
	agent.desiredManifest = Manifest{Revision: "revision-3", VerifyKey: base64.RawStdEncoding.EncodeToString(publicKey)}
	agent.mu.Unlock()
	if err := agent.syncManifest(context.Background()); err != nil {
		t.Fatalf("sync deletion manifest: %v", err)
	}
	if _, err := os.Stat(agent.cachePath(asset.ID)); !os.IsNotExist(err) {
		t.Fatalf("deleted asset remains in cache: %v", err)
	}
}

func TestApplySyncPayloadOnlyTriggersForInitialOrChangedManifest(t *testing.T) {
	agent := &Agent{
		runtime:     defaultRuntimeConfig(),
		syncTrigger: make(chan struct{}, 1),
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	payload := syncPayload{RuntimeConfig: defaultRuntimeConfig(), CDNManifest: Manifest{Revision: "revision-1"}}
	payload.Node.ID = "cdn-test"
	payload.Node.Kind = "cdn"

	agent.applySyncPayload(payload)
	select {
	case <-agent.syncTrigger:
	default:
		t.Fatal("initial payload did not trigger synchronization")
	}

	agent.applySyncPayload(payload)
	select {
	case <-agent.syncTrigger:
		t.Fatal("unchanged heartbeat payload triggered synchronization")
	default:
	}

	payload.CDNManifest.Revision = "revision-2"
	agent.applySyncPayload(payload)
	select {
	case <-agent.syncTrigger:
	default:
		t.Fatal("changed manifest did not trigger synchronization")
	}
}

func newTestAgent(t *testing.T, coreURL string) *Agent {
	t.Helper()
	agent, err := New(Config{
		CoreURL: coreURL, NodeToken: "node-token", Listen: ":0", DataDir: t.TempDir(),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return agent
}

func signedTestTicket(t *testing.T, privateKey ed25519.PrivateKey, claims TicketClaims) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(privateKey, payload))
}
