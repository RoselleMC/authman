package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RoselleMC/authman/internal/publicip"
	"golang.org/x/net/websocket"
)

type Agent struct {
	config Config
	logger *slog.Logger

	mu              sync.RWMutex
	state           persistentState
	nodeID          string
	runtime         RuntimeConfig
	desiredManifest Manifest
	verifyKey       ed25519.PublicKey
	authenticated   bool
	lastSyncAt      *time.Time
	lastSyncError   string

	accessMu         sync.Mutex
	deliveryAccesses map[string]deliveryAccess
	activeDeliveries map[string]struct{}
	accessLogBytes   int64
	accessCompactAt  int64

	bandwidthMu         sync.Mutex
	globalBandwidthNext time.Time
	egressMu            sync.Mutex
	egressWindowStarted time.Time
	egressWindowBytes   int64

	eventMu         sync.Mutex
	pendingEvents   []queuedDeliveryEvent
	eventLogOffset  int64
	eventAckedBytes int64

	syncMu           sync.Mutex
	syncTrigger      chan struct{}
	heartbeatTrigger chan struct{}
	eventWake        chan struct{}
	stateSaveTrigger chan struct{}
	httpClient       *http.Client
	wan              *publicip.Discoverer
}

func New(config Config, logger *slog.Logger) (*Agent, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(filepath.Join(config.DataDir, "cache"), 0o750); err != nil {
		return nil, err
	}
	agent := &Agent{
		config:           config,
		logger:           logger,
		state:            persistentState{CachedAssets: map[string]cachedAsset{}, DeliveryAccesses: map[string]deliveryAccess{}},
		runtime:          defaultRuntimeConfig(),
		deliveryAccesses: make(map[string]deliveryAccess),
		activeDeliveries: make(map[string]struct{}),
		syncTrigger:      make(chan struct{}, 1),
		heartbeatTrigger: make(chan struct{}, 1),
		eventWake:        make(chan struct{}, 1),
		stateSaveTrigger: make(chan struct{}, 1),
		httpClient: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ExpectContinueTimeout: time.Second,
		}},
	}
	if err := agent.loadState(); err != nil {
		return nil, err
	}
	if err := agent.loadEventQueue(); err != nil {
		return nil, err
	}
	if err := agent.migrateLegacyEvents(); err != nil {
		return nil, err
	}
	if err := agent.loadDeliveryAccesses(); err != nil {
		return nil, err
	}
	if err := agent.migrateLegacyDeliveryAccesses(); err != nil {
		return nil, err
	}
	if agent.state.InstanceFingerprint == "" {
		fingerprint, err := randomFingerprint()
		if err != nil {
			return nil, err
		}
		agent.state.InstanceFingerprint = fingerprint
		if err := agent.saveStateLocked(); err != nil {
			return nil, err
		}
	}
	agent.wan = publicip.New(nil)
	agent.verifyCachedState()
	return agent, nil
}

func defaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		HeartbeatIntervalSeconds:     60,
		WebSocketEnabled:             true,
		WebSocketReconnectMinSeconds: 2,
		WebSocketReconnectMaxSeconds: 60,
		ServingEnabled:               true,
		SyncIntervalSeconds:          30,
		SyncDownloadTimeoutSeconds:   3600,
	}
}

func (a *Agent) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.handleHealth)
	mux.HandleFunc("HEAD /healthz", a.handleHealth)
	mux.HandleFunc("GET /readyz", a.handleReady)
	mux.HandleFunc("HEAD /readyz", a.handleReady)
	mux.HandleFunc("GET /resource-packs/", a.handleResourcePack)
	mux.HandleFunc("HEAD /resource-packs/", a.handleResourcePack)
	server := &http.Server{Addr: a.config.Listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		a.logger.Info("Authman CDN HTTP server starting", "addr", a.config.Listen)
		errCh <- server.ListenAndServe()
	}()
	go a.heartbeatLoop(ctx)
	go a.syncLoop(ctx)
	go a.eventLoop(ctx)
	go a.statePersistenceLoop(ctx)
	go a.webSocketLoop(ctx)
	a.wakeEvents()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	for {
		if err := a.heartbeat(ctx); err != nil {
			a.logger.Warn("CDN heartbeat failed", "error", err)
		}
		interval := a.runtimeSnapshot().HeartbeatIntervalSeconds
		if interval < 10 {
			interval = 10
		}
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-a.heartbeatTrigger:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (a *Agent) triggerHeartbeat() {
	select {
	case a.heartbeatTrigger <- struct{}{}:
	default:
	}
}

func (a *Agent) heartbeat(ctx context.Context) error {
	status := a.statusReport()
	a.mu.RLock()
	fingerprint := a.state.InstanceFingerprint
	a.mu.RUnlock()
	body := map[string]any{
		"name":                 a.config.Name,
		"kind":                 "cdn",
		"instance_fingerprint": fingerprint,
		"plugin_version":       Version,
		"cdn_status":           status,
		"network":              a.wan.Report(ctx),
	}
	var envelope apiEnvelope
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	statusCode, err := a.coreJSON(requestCtx, http.MethodPost, "/api/node/heartbeat", body, &envelope)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 || envelope.Error != nil {
		a.setAuthenticated(false)
		if envelope.Error != nil {
			return fmt.Errorf("Core rejected heartbeat: %s: %s", envelope.Error.Code, envelope.Error.Message)
		}
		return fmt.Errorf("Core rejected heartbeat with HTTP %d", statusCode)
	}
	a.setAuthenticated(true)
	a.applySyncPayload(envelope.Data)
	return nil
}

func (a *Agent) applySyncPayload(payload syncPayload) {
	if strings.TrimSpace(payload.Node.ID) == "" || payload.Node.Kind != "cdn" {
		a.logger.Warn("ignored invalid CDN sync payload", "node_id", payload.Node.ID, "kind", payload.Node.Kind)
		return
	}
	runtime := normalizeRuntimeConfig(payload.RuntimeConfig)
	a.mu.Lock()
	previousMaxBandwidth := a.runtime.MaxBandwidthMbps
	previousManifestRevision := a.desiredManifest.Revision
	a.nodeID = payload.Node.ID
	a.runtime = runtime
	a.desiredManifest = payload.CDNManifest
	a.mu.Unlock()
	if previousMaxBandwidth != runtime.MaxBandwidthMbps {
		a.bandwidthMu.Lock()
		a.globalBandwidthNext = time.Time{}
		a.bandwidthMu.Unlock()
	}
	// Heartbeats return the same payload as websocket sync events. Triggering an
	// unconditional sync creates a sync -> heartbeat -> sync feedback loop.
	// A new process still needs one sync to restore the in-memory verification key.
	if previousManifestRevision == "" || previousManifestRevision != payload.CDNManifest.Revision {
		a.triggerSync()
	}
}

func normalizeRuntimeConfig(config RuntimeConfig) RuntimeConfig {
	defaults := defaultRuntimeConfig()
	if config.HeartbeatIntervalSeconds < 10 {
		config.HeartbeatIntervalSeconds = defaults.HeartbeatIntervalSeconds
	}
	if config.WebSocketReconnectMinSeconds < 1 {
		config.WebSocketReconnectMinSeconds = defaults.WebSocketReconnectMinSeconds
	}
	if config.WebSocketReconnectMaxSeconds < config.WebSocketReconnectMinSeconds {
		config.WebSocketReconnectMaxSeconds = max(config.WebSocketReconnectMinSeconds, defaults.WebSocketReconnectMaxSeconds)
	}
	if config.SyncIntervalSeconds < 5 {
		config.SyncIntervalSeconds = defaults.SyncIntervalSeconds
	}
	if config.SyncDownloadTimeoutSeconds < 60 {
		config.SyncDownloadTimeoutSeconds = defaults.SyncDownloadTimeoutSeconds
	}
	return config
}

func (a *Agent) setAuthenticated(value bool) {
	a.mu.Lock()
	a.authenticated = value
	a.mu.Unlock()
}

func (a *Agent) syncLoop(ctx context.Context) {
	for {
		interval := a.runtimeSnapshot().SyncIntervalSeconds
		if interval < 5 {
			interval = 30
		}
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-a.syncTrigger:
			timer.Stop()
		case <-timer.C:
		}
		if err := a.syncManifest(ctx); err != nil {
			a.logger.Warn("CDN manifest sync failed", "error", err)
		}
	}
}

func (a *Agent) triggerSync() {
	select {
	case a.syncTrigger <- struct{}{}:
	default:
	}
}

func (a *Agent) syncManifest(ctx context.Context) error {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	a.mu.RLock()
	manifest := a.desiredManifest
	authenticated := a.authenticated
	appliedRevision := a.state.AppliedRevision
	verificationReady := len(a.verifyKey) == ed25519.PublicKeySize
	a.mu.RUnlock()
	if !authenticated || manifest.Revision == "" {
		return nil
	}
	if appliedRevision == manifest.Revision && verificationReady {
		return nil
	}
	verifyKey, err := base64.RawStdEncoding.DecodeString(strings.TrimSpace(manifest.VerifyKey))
	if err != nil || len(verifyKey) != ed25519.PublicKeySize {
		return a.recordSyncFailure("manifest verify key is invalid")
	}
	desired := make(map[string]ManifestAsset, len(manifest.Assets))
	for _, asset := range manifest.Assets {
		if err := validateManifestAsset(asset); err != nil {
			return a.recordSyncFailure(err.Error())
		}
		desired[asset.ID] = asset
	}
	var syncErrors []string
	runtime := a.runtimeSnapshot()
	for _, asset := range manifest.Assets {
		if a.cachedAssetCurrent(asset) {
			continue
		}
		downloadCtx, cancel := context.WithTimeout(ctx, time.Duration(runtime.SyncDownloadTimeoutSeconds)*time.Second)
		err := a.downloadAsset(downloadCtx, asset)
		cancel()
		if err != nil {
			syncErrors = append(syncErrors, asset.ID+": "+err.Error())
		}
	}
	a.removeDeletedAssets(desired)
	if len(syncErrors) > 0 {
		return a.recordSyncFailure(strings.Join(syncErrors, "; "))
	}
	a.mu.Lock()
	a.state.AppliedRevision = manifest.Revision
	a.verifyKey = ed25519.PublicKey(append([]byte(nil), verifyKey...))
	now := time.Now().UTC()
	a.lastSyncAt = &now
	a.lastSyncError = ""
	err = a.saveStateLocked()
	a.mu.Unlock()
	if err != nil {
		return err
	}
	a.logger.Info("CDN manifest synchronized", "revision", manifest.Revision, "assets", len(manifest.Assets))
	a.triggerHeartbeat()
	return nil
}

func validateManifestAsset(asset ManifestAsset) error {
	if strings.TrimSpace(asset.ID) == "" || strings.ContainsAny(asset.ID, `/\\`) {
		return fmt.Errorf("manifest contains an invalid asset id")
	}
	if asset.SizeBytes <= 0 || len(asset.SHA256) != 64 || strings.TrimSpace(asset.DownloadPath) == "" {
		return fmt.Errorf("manifest asset %s has invalid metadata", asset.ID)
	}
	return nil
}

func (a *Agent) cachedAssetCurrent(asset ManifestAsset) bool {
	a.mu.RLock()
	cached, ok := a.state.CachedAssets[asset.ID]
	a.mu.RUnlock()
	if !ok || cached.SHA256 != asset.SHA256 || cached.SizeBytes != asset.SizeBytes {
		return false
	}
	info, err := os.Stat(a.cachePath(asset.ID))
	return err == nil && info.Mode().IsRegular() && info.Size() == asset.SizeBytes
}

func (a *Agent) downloadAsset(ctx context.Context, asset ManifestAsset) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.coreEndpoint(asset.DownloadPath), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+a.config.NodeToken)
	response, err := a.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
		return fmt.Errorf("Core returned HTTP %d", response.StatusCode)
	}
	temp, err := os.CreateTemp(filepath.Join(a.config.DataDir, "cache"), ".asset-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(response.Body, asset.SizeBytes+1))
	closeErr := temp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written != asset.SizeBytes {
		return fmt.Errorf("size mismatch: expected %d bytes, received %d", asset.SizeBytes, written)
	}
	actualSHA256 := hex.EncodeToString(hash.Sum(nil))
	if !strings.EqualFold(actualSHA256, asset.SHA256) {
		return fmt.Errorf("SHA-256 mismatch")
	}
	if err := os.Chmod(tempPath, 0o640); err != nil {
		return err
	}
	if err := os.Rename(tempPath, a.cachePath(asset.ID)); err != nil {
		return err
	}
	a.mu.Lock()
	a.state.CachedAssets[asset.ID] = cachedAsset{ID: asset.ID, Filename: asset.Filename, SizeBytes: asset.SizeBytes, SHA256: strings.ToLower(asset.SHA256)}
	err = a.saveStateLocked()
	a.mu.Unlock()
	return err
}

func (a *Agent) removeDeletedAssets(desired map[string]ManifestAsset) {
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := false
	for id := range a.state.CachedAssets {
		if _, ok := desired[id]; ok {
			continue
		}
		_ = os.Remove(a.cachePath(id))
		delete(a.state.CachedAssets, id)
		changed = true
	}
	if changed {
		_ = a.saveStateLocked()
	}
}

func (a *Agent) recordSyncFailure(message string) error {
	message = truncate(message, 2000)
	a.mu.Lock()
	a.lastSyncError = message
	a.mu.Unlock()
	a.triggerHeartbeat()
	return errors.New(message)
}

func (a *Agent) statusReport() map[string]any {
	a.mu.RLock()
	desired := make(map[string]ManifestAsset, len(a.desiredManifest.Assets))
	for _, asset := range a.desiredManifest.Assets {
		desired[asset.ID] = asset
	}
	ids := make([]string, 0, len(a.state.CachedAssets))
	var cachedBytes int64
	for id, cached := range a.state.CachedAssets {
		asset, ok := desired[id]
		if ok && strings.EqualFold(asset.SHA256, cached.SHA256) && asset.SizeBytes == cached.SizeBytes {
			ids = append(ids, id)
			cachedBytes += cached.SizeBytes
		}
	}
	sort.Strings(ids)
	manifestRevision := a.state.AppliedRevision
	completedTransfers := a.state.CompletedTransfers
	failedTransfers := a.state.FailedTransfers
	lastSyncAt := a.lastSyncAt
	lastSyncError := a.lastSyncError
	a.mu.RUnlock()

	a.accessMu.Lock()
	active := make([]string, 0, len(a.activeDeliveries))
	for id := range a.activeDeliveries {
		active = append(active, id)
	}
	a.accessMu.Unlock()
	sort.Strings(active)

	a.egressMu.Lock()
	egress := int64(0)
	elapsed := time.Since(a.egressWindowStarted)
	if !a.egressWindowStarted.IsZero() && elapsed > 0 {
		egress = int64(float64(a.egressWindowBytes) / elapsed.Seconds())
		if elapsed >= 5*time.Second {
			a.egressWindowStarted = time.Now()
			a.egressWindowBytes = 0
		}
	}
	a.egressMu.Unlock()
	return map[string]any{
		"manifest_revision":       manifestRevision,
		"cached_assets":           len(ids),
		"cached_asset_ids":        ids,
		"cached_bytes":            cachedBytes,
		"active_transfers":        len(active),
		"active_delivery_ids":     active,
		"egress_bytes_per_second": egress,
		"completed_transfers":     completedTransfers,
		"failed_transfers":        failedTransfers,
		"last_sync_at":            lastSyncAt,
		"last_sync_error":         lastSyncError,
	}
}

func (a *Agent) webSocketLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		runtime := a.runtimeSnapshot()
		if !runtime.WebSocketEnabled || !a.isAuthenticated() {
			backoff = time.Second
			sleepContext(ctx, 5*time.Second)
			continue
		}
		connectedFor, err := a.serveWebSocket(ctx)
		if err != nil && ctx.Err() == nil {
			a.logger.Debug("CDN websocket disconnected", "error", err)
		}
		minimum := time.Duration(max(runtime.WebSocketReconnectMinSeconds, 1)) * time.Second
		maximum := time.Duration(max(runtime.WebSocketReconnectMaxSeconds, runtime.WebSocketReconnectMinSeconds)) * time.Second
		stable := connectedFor >= 30*time.Second
		if stable || backoff < minimum {
			backoff = minimum
		}
		sleepContext(ctx, backoff)
		if !stable {
			backoff *= 2
			if backoff > maximum {
				backoff = maximum
			}
		}
	}
}

func (a *Agent) serveWebSocket(ctx context.Context) (time.Duration, error) {
	wsURL, err := url.Parse(a.coreEndpoint("/api/node/events"))
	if err != nil {
		return 0, err
	}
	if wsURL.Scheme == "https" {
		wsURL.Scheme = "wss"
	} else {
		wsURL.Scheme = "ws"
	}
	config, err := websocket.NewConfig(wsURL.String(), a.config.CoreURL)
	if err != nil {
		return 0, err
	}
	config.Header.Set("Authorization", "Bearer "+a.config.NodeToken)
	a.mu.RLock()
	config.Header.Set("X-Authman-Instance", a.state.InstanceFingerprint)
	a.mu.RUnlock()
	connection, err := websocket.DialConfig(config)
	if err != nil {
		return 0, err
	}
	connectedAt := time.Now()
	defer connection.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = connection.Close()
		case <-done:
		}
	}()
	for {
		var raw []byte
		if err := websocket.Message.Receive(connection, &raw); err != nil {
			return time.Since(connectedAt), err
		}
		var event struct {
			Type  string          `json:"type"`
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			continue
		}
		switch event.Type {
		case "sync":
			var payload syncPayload
			if json.Unmarshal(event.Data, &payload) == nil {
				a.applySyncPayload(payload)
			}
		case "revoked", "error":
			a.setAuthenticated(false)
			return time.Since(connectedAt), fmt.Errorf("Core revoked CDN node access")
		case "ping":
			_ = websocket.Message.Send(connection, `{"type":"pong"}`)
		}
	}
}

func (a *Agent) coreJSON(ctx context.Context, method string, path string, body any, destination any) (int, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = strings.NewReader(string(payload))
	}
	request, err := http.NewRequestWithContext(ctx, method, a.coreEndpoint(path), reader)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+a.config.NodeToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := a.httpClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(response.Body, 8*1024*1024))
	if destination != nil {
		if err := decoder.Decode(destination); err != nil {
			return response.StatusCode, err
		}
	}
	return response.StatusCode, nil
}

func (a *Agent) coreEndpoint(path string) string {
	return strings.TrimRight(a.config.CoreURL, "/") + "/" + strings.TrimLeft(path, "/")
}

func (a *Agent) runtimeSnapshot() RuntimeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.runtime
}

func (a *Agent) isAuthenticated() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.authenticated
}

func (a *Agent) cachePath(id string) string {
	return filepath.Join(a.config.DataDir, "cache", filepath.Base(id)+".zip")
}

func randomFingerprint() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func sleepContext(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return value[:limit]
	}
	return value
}
