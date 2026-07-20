package agent

import "time"

const Version = "0.1.0"

type RuntimeConfig struct {
	NodeName                     string  `json:"node_name"`
	HeartbeatIntervalSeconds     int     `json:"heartbeat_interval_seconds"`
	WebSocketEnabled             bool    `json:"websocket_enabled"`
	WebSocketReconnectMinSeconds int     `json:"websocket_reconnect_min_seconds"`
	WebSocketReconnectMaxSeconds int     `json:"websocket_reconnect_max_seconds"`
	PublicBaseURL                string  `json:"public_base_url"`
	ServingEnabled               bool    `json:"serving_enabled"`
	SyncIntervalSeconds          int     `json:"sync_interval_seconds"`
	SyncDownloadTimeoutSeconds   int     `json:"sync_download_timeout_seconds"`
	MaxConcurrentTransfers       int     `json:"max_concurrent_transfers"`
	MaxBandwidthMbps             float64 `json:"max_bandwidth_mbps"`
	PerTransferBandwidthMbps     float64 `json:"per_transfer_bandwidth_mbps"`
}

type Manifest struct {
	Version     int             `json:"version"`
	Revision    string          `json:"revision"`
	GeneratedAt time.Time       `json:"generated_at"`
	VerifyKey   string          `json:"verify_key"`
	Assets      []ManifestAsset `json:"assets"`
}

type ManifestAsset struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Filename     string `json:"filename"`
	ContentType  string `json:"content_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA1         string `json:"sha1"`
	SHA256       string `json:"sha256"`
	DownloadPath string `json:"download_path"`
}

type TicketClaims struct {
	Version    int    `json:"v"`
	NodeID     string `json:"node_id"`
	AssetID    string `json:"asset_id"`
	DeliveryID string `json:"delivery_id"`
	ExpiresAt  int64  `json:"expires_at"`
}

type deliveryEvent struct {
	DeliveryID     string `json:"delivery_id"`
	Status         string `json:"status"`
	BytesDelivered int64  `json:"bytes_delivered"`
	Error          string `json:"error"`
}

type cachedAsset struct {
	ID        string `json:"id"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type deliveryAccess struct {
	ExpiresAt int64               `json:"expires_at"`
	Attempts  int                 `json:"attempts"`
	Consumed  bool                `json:"consumed"`
	Ranges    []deliveryByteRange `json:"ranges,omitempty"`
}

type deliveryByteRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type persistentState struct {
	InstanceFingerprint string                    `json:"instance_fingerprint"`
	AppliedRevision     string                    `json:"applied_revision"`
	CompletedTransfers  int64                     `json:"completed_transfers"`
	FailedTransfers     int64                     `json:"failed_transfers"`
	CachedAssets        map[string]cachedAsset    `json:"cached_assets"`
	DeliveryAccesses    map[string]deliveryAccess `json:"delivery_accesses,omitempty"`
	PendingEvents       []deliveryEvent           `json:"pending_events,omitempty"` // Migrated to the append-only event journal.
}

type syncPayload struct {
	Node struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"node"`
	RuntimeConfig RuntimeConfig `json:"runtime_config"`
	CDNManifest   Manifest      `json:"cdn_manifest"`
}

type apiEnvelope struct {
	Data  syncPayload `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}
