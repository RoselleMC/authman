package server

import (
	"archive/zip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RoselleMC/authman/core/internal/api"
	"github.com/RoselleMC/authman/core/internal/audit"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/node"
	"github.com/RoselleMC/authman/core/internal/store"
	"github.com/google/uuid"
)

const (
	maxCDNAssetBytes          = int64(512 * 1024 * 1024)
	cdnSigningSettingKey      = "cdn_signing_key"
	cdnMaintenanceInterval    = 30 * time.Second
	cdnDeliveryRetention      = 30 * 24 * time.Hour
	cdnDefaultTicketTTL       = 15 * time.Minute
	cdnDefaultProbeTimeout    = 4 * time.Second
	cdnStatusFreshnessMinimum = 90 * time.Second
	cdnReservationLoadWindow  = 2 * time.Minute
)

type nodeCDNStatusReport struct {
	ManifestRevision     string     `json:"manifest_revision"`
	CachedAssets         int        `json:"cached_assets"`
	CachedAssetIDs       []string   `json:"cached_asset_ids"`
	CachedBytes          int64      `json:"cached_bytes"`
	ActiveTransfers      int        `json:"active_transfers"`
	ActiveDeliveryIDs    []string   `json:"active_delivery_ids"`
	EgressBytesPerSecond int64      `json:"egress_bytes_per_second"`
	CompletedTransfers   int64      `json:"completed_transfers"`
	FailedTransfers      int64      `json:"failed_transfers"`
	LastSyncAt           *time.Time `json:"last_sync_at"`
	LastSyncError        string     `json:"last_sync_error"`
}

type cdnDeliveryEventRequest struct {
	DeliveryID     string `json:"delivery_id"`
	Status         string `json:"status"`
	BytesDelivered int64  `json:"bytes_delivered"`
	Error          string `json:"error"`
}

type downstreamResourcePackStatusRequest struct {
	DeliveryID string `json:"delivery_id"`
	PackID     string `json:"pack_id"`
	Status     string `json:"status"`
}

type updateCDNAssetRequest struct {
	Name string `json:"name"`
}

type cdnManifestAsset struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Filename     string `json:"filename"`
	ContentType  string `json:"content_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA1         string `json:"sha1"`
	SHA256       string `json:"sha256"`
	DownloadPath string `json:"download_path"`
}

type cdnTicketClaims struct {
	Version    int    `json:"v"`
	NodeID     string `json:"node_id"`
	AssetID    string `json:"asset_id"`
	DeliveryID string `json:"delivery_id"`
	ExpiresAt  int64  `json:"expires_at"`
}

type cdnCandidate struct {
	node   node.Node
	status store.CDNNodeStatus
	config map[string]any
	score  float64
}

func (s *Server) requireCDNNodeRoute(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, authErr := s.requireAdmin(r, false); authErr != nil {
			api.WriteError(w, authErr)
			return
		}
		n, err := s.nodes.Get(r.Context(), strings.TrimSpace(r.PathValue("id")))
		if err != nil || !node.IsCDN(n.Mode) {
			api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.node_not_found", "CDN node not found"))
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminListCDNNodes(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdminPermission(r, false, "nodes.read"); err != nil {
		api.WriteError(w, err)
		return
	}
	s.writeAdminNodes(w, r, "cdn")
}

func (s *Server) handleAdminCreateCDNNode(w http.ResponseWriter, r *http.Request) {
	s.handleAdminCreateNodeWithKind(w, r, "cdn")
}

func (s *Server) handleAdminCDNAssets(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdminPermission(r, false, "nodes.read"); err != nil {
		api.WriteError(w, err)
		return
	}
	assets := s.store.ListCDNAssets(r.Context())
	rows := make([]map[string]any, 0, len(assets))
	for _, asset := range assets {
		rows = append(rows, s.cdnAssetData(r.Context(), asset))
	}
	api.WriteJSON(w, http.StatusOK, rows, nil)
}

func (s *Server) handleAdminUploadCDNAsset(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdminPermission(r, true, "nodes.write")
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCDNAssetBytes+(2<<20))
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_upload_invalid", "invalid resource-pack upload"))
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_file_required", "resource-pack file is required"))
		return
	}
	defer file.Close()
	asset, err := s.storeCDNAssetUpload(r.Context(), file, header, strings.TrimSpace(r.FormValue("name")))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_invalid", err.Error()))
		return
	}
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetSystem, asset.ID, "cdn.asset.upload", map[string]any{
		"name": asset.Name, "filename": asset.Filename, "size_bytes": asset.SizeBytes, "sha256": asset.SHA256,
	})
	s.pushAllNodeSync(r.Context(), "cdn.asset.upload")
	api.WriteJSON(w, http.StatusCreated, s.cdnAssetData(r.Context(), asset), nil)
}

func (s *Server) handleAdminUpdateCDNAsset(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdminPermission(r, true, "nodes.write")
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	asset, err := s.store.GetCDNAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.asset_not_found", "resource-pack asset not found"))
		return
	}
	var req updateCDNAssetRequest
	if decodeErr := api.DecodeJSON(r, &req); decodeErr != nil {
		api.WriteError(w, decodeErr)
		return
	}
	asset.Name = strings.TrimSpace(req.Name)
	if asset.Name == "" {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_name_required", "resource-pack name is required"))
		return
	}
	asset, err = s.store.UpsertCDNAsset(r.Context(), asset)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "cdn.asset_save_failed", "failed to save resource-pack asset"))
		return
	}
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetSystem, asset.ID, "cdn.asset.update", map[string]any{"name": asset.Name})
	s.pushAllNodeSync(r.Context(), "cdn.asset.update")
	api.WriteJSON(w, http.StatusOK, s.cdnAssetData(r.Context(), asset), nil)
}

func (s *Server) handleAdminDeleteCDNAsset(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdminPermission(r, true, "nodes.write")
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	s.resourcePackMu.Lock()
	defer s.resourcePackMu.Unlock()
	asset, err := s.store.GetCDNAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.asset_not_found", "resource-pack asset not found"))
		return
	}
	now := time.Now().UTC()
	cancelledDeliveries, err := s.store.DeleteCDNAsset(r.Context(), asset.ID, "resource-pack asset deleted", now)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "cdn.asset_delete_failed", "failed to delete resource-pack asset"))
		return
	}
	_ = os.Remove(filepath.Join(s.cfg.FileDataDir, filepath.Base(asset.StorageFilename)))
	referencesRemoved := s.removeCDNAssetReferences(r.Context(), asset.ID)
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetSystem, asset.ID, "cdn.asset.delete", map[string]any{
		"name": asset.Name, "references_removed": referencesRemoved, "deliveries_cancelled": cancelledDeliveries,
	})
	s.pushAllNodeSync(r.Context(), "cdn.asset.delete")
	api.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "references_removed": referencesRemoved, "deliveries_cancelled": cancelledDeliveries}, nil)
}

func (s *Server) storeCDNAssetUpload(ctx context.Context, source multipart.File, header *multipart.FileHeader, name string) (store.CDNAsset, error) {
	if header == nil {
		return store.CDNAsset{}, fmt.Errorf("resource-pack file is required")
	}
	filename := filepath.Base(strings.TrimSpace(header.Filename))
	if filename == "." || filename == "" {
		filename = "resource-pack.zip"
	}
	if !strings.EqualFold(filepath.Ext(filename), ".zip") {
		return store.CDNAsset{}, fmt.Errorf("resource pack must be a ZIP file")
	}
	if header.Size > maxCDNAssetBytes {
		return store.CDNAsset{}, fmt.Errorf("resource pack exceeds the %d MiB limit", maxCDNAssetBytes/(1024*1024))
	}
	if err := os.MkdirAll(s.cfg.FileDataDir, 0o750); err != nil {
		return store.CDNAsset{}, err
	}
	temp, err := os.CreateTemp(s.cfg.FileDataDir, ".cdn-upload-*.zip")
	if err != nil {
		return store.CDNAsset{}, err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	sha1Hash := sha1.New()
	sha256Hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(temp, sha1Hash, sha256Hash), io.LimitReader(source, maxCDNAssetBytes+1))
	closeErr := temp.Close()
	if copyErr != nil {
		return store.CDNAsset{}, copyErr
	}
	if closeErr != nil {
		return store.CDNAsset{}, closeErr
	}
	if written <= 0 {
		return store.CDNAsset{}, fmt.Errorf("resource pack is empty")
	}
	if written > maxCDNAssetBytes {
		return store.CDNAsset{}, fmt.Errorf("resource pack exceeds the %d MiB limit", maxCDNAssetBytes/(1024*1024))
	}
	if err := validateResourcePackZIP(tempPath); err != nil {
		return store.CDNAsset{}, err
	}
	id := uuid.NewString()
	storageFilename := id + ".zip"
	destination := filepath.Join(s.cfg.FileDataDir, storageFilename)
	if err := os.Rename(tempPath, destination); err != nil {
		return store.CDNAsset{}, err
	}
	if name == "" {
		name = strings.TrimSuffix(filename, filepath.Ext(filename))
	}
	now := time.Now().UTC()
	asset, err := s.store.UpsertCDNAsset(ctx, store.CDNAsset{
		ID: id, Name: name, Filename: filename, ContentType: "application/zip", StorageFilename: storageFilename,
		SizeBytes: written, SHA1: hex.EncodeToString(sha1Hash.Sum(nil)), SHA256: hex.EncodeToString(sha256Hash.Sum(nil)), CreatedAt: now,
	})
	if err != nil {
		_ = os.Remove(destination)
		return store.CDNAsset{}, err
	}
	return asset, nil
}

func validateResourcePackZIP(filename string) error {
	reader, err := zip.OpenReader(filename)
	if err != nil {
		return fmt.Errorf("resource pack is not a valid ZIP file")
	}
	defer reader.Close()
	if len(reader.File) > 100000 {
		return fmt.Errorf("resource pack contains too many files")
	}
	for _, entry := range reader.File {
		if entry.Name == "pack.mcmeta" {
			if entry.FileInfo().IsDir() {
				return fmt.Errorf("pack.mcmeta must be a file")
			}
			if entry.UncompressedSize64 > 1024*1024 {
				return fmt.Errorf("pack.mcmeta is too large")
			}
			file, err := entry.Open()
			if err != nil {
				return fmt.Errorf("pack.mcmeta cannot be read")
			}
			content, readErr := io.ReadAll(io.LimitReader(file, 1024*1024+1))
			closeErr := file.Close()
			if readErr != nil || closeErr != nil || len(content) > 1024*1024 {
				return fmt.Errorf("pack.mcmeta cannot be read")
			}
			var metadata struct {
				Pack json.RawMessage `json:"pack"`
			}
			var pack map[string]json.RawMessage
			if json.Unmarshal(content, &metadata) != nil || len(metadata.Pack) == 0 || json.Unmarshal(metadata.Pack, &pack) != nil || pack == nil {
				return fmt.Errorf("pack.mcmeta must be valid JSON with a pack object")
			}
			return nil
		}
	}
	return fmt.Errorf("resource pack does not contain pack.mcmeta at its root")
}

func (s *Server) handleNodeCDNAsset(w http.ResponseWriter, r *http.Request) {
	n, nodeErr := s.requireNode(r)
	if nodeErr != nil {
		api.WriteError(w, nodeErr)
		return
	}
	if !node.IsCDN(n.Mode) {
		api.WriteError(w, api.NewError(http.StatusForbidden, "node.kind_forbidden", "only CDN nodes can synchronize resource-pack assets"))
		return
	}
	asset, err := s.store.GetCDNAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.asset_not_found", "resource-pack asset not found"))
		return
	}
	file, err := os.Open(filepath.Join(s.cfg.FileDataDir, filepath.Base(asset.StorageFilename)))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.asset_content_missing", "resource-pack content is unavailable"))
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", asset.ContentType)
	w.Header().Set("ETag", `"`+asset.SHA256+`"`)
	w.Header().Set("X-Content-SHA1", asset.SHA1)
	w.Header().Set("X-Content-SHA256", asset.SHA256)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, asset.Filename, asset.UpdatedAt, file)
}

func (s *Server) recordCDNNodeStatus(r *http.Request, n node.Node, report *nodeCDNStatusReport, now time.Time) {
	if report == nil || !node.IsCDN(n.Mode) {
		return
	}
	status, err := s.store.GetCDNNodeStatus(r.Context(), n.ID)
	if err != nil {
		status = store.CDNNodeStatus{NodeID: n.ID}
	}
	observedIP := normalizeClientIPValue(clientIP(r))
	if observedIP != "" && (status.ObservedIP != observedIP || status.Geo == nil) {
		status.ObservedIP = observedIP
		status.Geo = s.lookupIPGeo(r.Context(), observedIP)
	} else if observedIP != "" {
		// The configured local databases may gain ASN/ISP coverage at runtime.
		// Cached resolver lookups keep this heartbeat refresh inexpensive.
		if refreshed := s.lookupIPGeo(r.Context(), observedIP); refreshed != nil {
			status.Geo = refreshed
		}
	}
	status.ManifestRevision = strings.TrimSpace(report.ManifestRevision)
	status.CachedAssetIDs = cleanCDNIDs(report.CachedAssetIDs, 10000)
	status.CachedAssets = max(report.CachedAssets, len(status.CachedAssetIDs))
	status.CachedBytes = max(report.CachedBytes, int64(0))
	status.ActiveDeliveryIDs = cleanCDNIDs(report.ActiveDeliveryIDs, 10000)
	status.ActiveTransfers = max(report.ActiveTransfers, len(status.ActiveDeliveryIDs))
	status.EgressBytesPerSecond = max(report.EgressBytesPerSecond, int64(0))
	status.CompletedTransfers = max(report.CompletedTransfers, int64(0))
	status.FailedTransfers = max(report.FailedTransfers, int64(0))
	status.LastSyncAt = report.LastSyncAt
	status.LastSyncError = truncateCDNError(report.LastSyncError)
	status.ReportedAt = now.UTC()
	if _, err := s.store.UpsertCDNNodeStatus(r.Context(), status); err != nil {
		s.logger.Warn("failed to record CDN node status", "node_id", n.ID, "err", err)
		return
	}
	config := s.nodeRuntimeConfig(r.Context(), n)
	probeFreshness := time.Duration(max(intValue(config["health_probe_interval_seconds"], 30), 10)) * time.Second
	if status.LastProbeAt == nil || !status.Reachable || status.ProbeError != "" || now.Sub(*status.LastProbeAt) >= probeFreshness {
		go func(nodeID string) {
			ctx, cancel := context.WithTimeout(context.Background(), cdnDefaultProbeTimeout+time.Second)
			defer cancel()
			if current, err := s.nodes.Get(ctx, nodeID); err == nil {
				_, _ = s.probeCDNNode(ctx, current)
			}
		}(n.ID)
	}
}

func cleanCDNIDs(values []string, limit int) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, min(len(values), limit))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
		if len(out) >= limit {
			break
		}
	}
	sort.Strings(out)
	return out
}

func truncateCDNError(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 2000 {
		return value[:2000]
	}
	return value
}

func (s *Server) cdnManifestData(ctx context.Context) map[string]any {
	assets := s.referencedCDNAssets(ctx)
	manifestAssets := make([]cdnManifestAsset, 0, len(assets))
	for _, asset := range assets {
		manifestAssets = append(manifestAssets, cdnManifestAsset{
			ID: asset.ID, Name: asset.Name, Filename: asset.Filename, ContentType: asset.ContentType,
			SizeBytes: asset.SizeBytes, SHA1: asset.SHA1, SHA256: asset.SHA256,
			DownloadPath: "/api/node/cdn/assets/" + url.PathEscape(asset.ID),
		})
	}
	_, publicKey, err := s.cdnSigningKeys(ctx)
	if err != nil {
		s.logger.Error("failed to prepare CDN signing key", "err", err)
	}
	return map[string]any{
		"version":      1,
		"revision":     cdnManifestRevision(assets, publicKey),
		"generated_at": time.Now().UTC(),
		"verify_key":   base64.RawStdEncoding.EncodeToString(publicKey),
		"assets":       manifestAssets,
	}
}

func cdnManifestRevision(assets []store.CDNAsset, verifyKey []byte) string {
	ordered := append([]store.CDNAsset(nil), assets...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	h := sha256.New()
	_, _ = h.Write(verifyKey)
	_, _ = io.WriteString(h, "\n")
	for _, asset := range ordered {
		_, _ = io.WriteString(h, asset.ID+"\x00"+asset.SHA256+"\x00"+strconv.FormatInt(asset.SizeBytes, 10)+"\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) cdnSigningKeys(ctx context.Context) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	s.cdnSigningMu.Lock()
	defer s.cdnSigningMu.Unlock()
	if setting, err := s.store.GetSystemSetting(ctx, cdnSigningSettingKey); err == nil {
		if encoded, ok := setting["private_key"].(string); ok {
			if raw, decodeErr := base64.RawStdEncoding.DecodeString(encoded); decodeErr == nil && len(raw) == ed25519.PrivateKeySize {
				privateKey := ed25519.PrivateKey(append([]byte(nil), raw...))
				return privateKey, privateKey.Public().(ed25519.PublicKey), nil
			}
		}
	}
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	setting, err := s.store.GetOrCreateSystemSetting(ctx, cdnSigningSettingKey, map[string]any{
		"version": 1, "private_key": base64.RawStdEncoding.EncodeToString(privateKey), "public_key": base64.RawStdEncoding.EncodeToString(publicKey),
	})
	if err != nil {
		return nil, nil, err
	}
	encoded, _ := setting["private_key"].(string)
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, nil, fmt.Errorf("persisted CDN signing key is invalid")
	}
	privateKey = ed25519.PrivateKey(append([]byte(nil), raw...))
	return privateKey, privateKey.Public().(ed25519.PublicKey), nil
}

func (s *Server) currentCDNManifestRevision(ctx context.Context) (string, error) {
	_, publicKey, err := s.cdnSigningKeys(ctx)
	if err != nil {
		return "", err
	}
	return cdnManifestRevision(s.referencedCDNAssets(ctx), publicKey), nil
}

func (s *Server) signCDNTicket(ctx context.Context, claims cdnTicketClaims) (string, error) {
	privateKey, _, err := s.cdnSigningKeys(ctx)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signature := ed25519.Sign(privateKey, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func (s *Server) cdnDecoratedDownstreamTarget(ctx context.Context, target store.DownstreamTarget, passportID string, profileID string, playerIP string) (map[string]any, *api.Error) {
	data := store.DownstreamTargetData(target)
	if !target.ResourcePackEnabled || len(target.ResourcePacks) == 0 {
		return data, nil
	}
	playerGeo := s.lookupIPGeo(ctx, playerIP)

	created := make([]store.CDNDelivery, 0, len(target.ResourcePacks))
	resultPacks := make([]map[string]any, 0, len(target.ResourcePacks))
	for _, configured := range target.ResourcePacks {
		pack := cloneAnyMap(configured)
		if !isCDNResourcePack(pack) {
			if strings.TrimSpace(stringValue(pack["url"], "")) != "" {
				resultPacks = append(resultPacks, pack)
			}
			continue
		}
		assetID := strings.TrimSpace(stringValue(pack["asset_id"], ""))
		asset, err := s.store.GetCDNAsset(ctx, assetID)
		if err != nil {
			if target.ResourcePackRequired {
				return nil, api.NewError(http.StatusServiceUnavailable, "cdn.asset_unavailable", "required resource-pack asset is unavailable")
			}
			s.logger.Warn("skipping unavailable optional CDN resource pack", "server_id", target.ServerID, "asset_id", assetID)
			continue
		}
		excluded := make(map[string]struct{})
		var selected cdnCandidate
		var config map[string]any
		var delivery store.CDNDelivery
		var ticket string
		for {
			selected, err = s.selectCDNNode(ctx, asset, playerGeo, excluded)
			if err != nil {
				if target.ResourcePackRequired {
					s.cancelCDNDeliveries(ctx, created, "resource-pack assignment failed")
					return nil, api.NewError(http.StatusServiceUnavailable, "cdn.node_unavailable", "no eligible CDN node is available for the required resource pack")
				}
				s.logger.Warn("skipping optional CDN resource pack without eligible node", "server_id", target.ServerID, "asset_id", assetID, "err", err)
				break
			}
			config = s.nodeRuntimeConfig(ctx, selected.node)
			ttl := time.Duration(intValue(config["ticket_ttl_seconds"], int(cdnDefaultTicketTTL/time.Second))) * time.Second
			now := time.Now().UTC()
			delivery = store.CDNDelivery{
				ID: uuid.NewString(), AssetID: asset.ID, NodeID: selected.node.ID, PassportID: passportID, ProfileID: profileID,
				ServerID: target.ServerID, PlayerIP: playerIP, PlayerGeo: playerGeo, Status: "reserved", CreatedAt: now, ExpiresAt: now.Add(ttl),
			}
			ticket, err = s.signCDNTicket(ctx, cdnTicketClaims{
				Version: 1, NodeID: delivery.NodeID, AssetID: delivery.AssetID, DeliveryID: delivery.ID, ExpiresAt: delivery.ExpiresAt.Unix(),
			})
			if err != nil {
				s.cancelCDNDeliveries(ctx, created, "ticket signing failed")
				return nil, api.NewError(http.StatusInternalServerError, "cdn.ticket_failed", "failed to prepare resource-pack download")
			}
			maxConcurrent := intValue(config["max_concurrent_transfers"], 0)
			reportedActive := max(selected.status.ActiveTransfers, len(selected.status.ActiveDeliveryIDs))
			var reserved bool
			delivery, reserved, err = s.store.ReserveCDNDelivery(ctx, delivery, maxConcurrent, reportedActive, now.Add(-cdnReservationLoadWindow))
			if err != nil {
				s.cancelCDNDeliveries(ctx, created, "delivery reservation failed")
				return nil, api.NewError(http.StatusInternalServerError, "cdn.delivery_failed", "failed to reserve resource-pack download")
			}
			if reserved {
				break
			}
			excluded[selected.node.ID] = struct{}{}
			delivery = store.CDNDelivery{}
		}
		if delivery.ID == "" {
			continue
		}
		created = append(created, delivery)
		publicBase := strings.TrimRight(stringValue(config["public_base_url"], ""), "/")
		filename := url.PathEscape(filepath.Base(asset.Filename))
		downloadURL := publicBase + "/resource-packs/" + url.PathEscape(asset.ID) + "/" + filename + "?ticket=" + url.QueryEscape(ticket)
		pack["source"] = "cdn"
		pack["asset_id"] = asset.ID
		pack["delivery_id"] = delivery.ID
		pack["url"] = downloadURL
		pack["hash"] = asset.SHA1
		if strings.TrimSpace(stringValue(pack["name"], "")) == "" {
			pack["name"] = asset.Name
		}
		resultPacks = append(resultPacks, pack)
	}
	data["resource_packs"] = resultPacks
	return data, nil
}

func (s *Server) cancelCDNDeliveries(ctx context.Context, deliveries []store.CDNDelivery, reason string) {
	now := time.Now().UTC()
	for _, delivery := range deliveries {
		delivery.Status = "cancelled"
		delivery.LastError = reason
		delivery.CompletedAt = &now
		_, _ = s.store.UpsertCDNDelivery(ctx, delivery)
	}
}

func isCDNResourcePack(pack map[string]any) bool {
	source := strings.ToLower(strings.TrimSpace(stringValue(pack["source"], "")))
	return source == "cdn" || (source == "" && strings.TrimSpace(stringValue(pack["asset_id"], "")) != "")
}

func cloneAnyMap(source map[string]any) map[string]any {
	out := make(map[string]any, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

func (s *Server) selectCDNNode(ctx context.Context, asset store.CDNAsset, playerGeo *identity.IPGeo, excluded map[string]struct{}) (cdnCandidate, error) {
	manifestRevision, err := s.currentCDNManifestRevision(ctx)
	if err != nil {
		return cdnCandidate{}, err
	}
	now := time.Now().UTC()
	candidates := make([]cdnCandidate, 0)
	for _, n := range s.nodes.List(ctx) {
		if _, skip := excluded[n.ID]; skip {
			continue
		}
		if !node.IsCDN(n.Mode) || n.Disabled || nodeStatus(n) != "active" {
			continue
		}
		config := s.nodeRuntimeConfig(ctx, n)
		if !boolValue(config["serving_enabled"], true) || strings.TrimSpace(stringValue(config["public_base_url"], "")) == "" {
			continue
		}
		status, err := s.store.GetCDNNodeStatus(ctx, n.ID)
		if err != nil || status.ReportedAt.IsZero() {
			continue
		}
		heartbeatFreshness := time.Duration(max(intValue(config["heartbeat_interval_seconds"], 60)*3, int(cdnStatusFreshnessMinimum/time.Second))) * time.Second
		if now.Sub(status.ReportedAt) > heartbeatFreshness {
			continue
		}
		probeFreshness := time.Duration(max(intValue(config["health_probe_interval_seconds"], 30)*3, 90)) * time.Second
		if !status.Reachable || status.ProbeError != "" || status.LastProbeAt == nil || now.Sub(*status.LastProbeAt) > probeFreshness {
			continue
		}
		if status.ManifestRevision != manifestRevision || status.LastSyncError != "" {
			continue
		}
		if !containsCDNID(status.CachedAssetIDs, asset.ID) {
			continue
		}
		assignedLoad := s.store.CountActiveCDNDeliveries(ctx, n.ID, now, now.Add(-cdnReservationLoadWindow))
		assignedLoad = max(assignedLoad, len(status.ActiveDeliveryIDs))
		activeLoad := max(status.ActiveTransfers, assignedLoad)
		maxConcurrent := intValue(config["max_concurrent_transfers"], 0)
		if maxConcurrent > 0 && activeLoad >= maxConcurrent {
			continue
		}
		maxMbps := cdnFloatValue(config["max_bandwidth_mbps"], 0)
		if maxMbps > 0 && float64(status.EgressBytesPerSecond)*8 >= maxMbps*1000*1000*0.98 {
			continue
		}
		nodeGeo := effectiveCDNNodeGeo(config, status.Geo)
		if !cdnScopeAllows(config, nodeGeo, playerGeo) {
			continue
		}
		loadPenalty := 0.0
		if maxConcurrent > 0 {
			loadPenalty = float64(activeLoad) / float64(maxConcurrent) * 2000
		} else {
			loadPenalty = float64(activeLoad) * 25
		}
		total := status.CompletedTransfers + status.FailedTransfers
		failureRate := float64(status.FailedTransfers+1) / float64(total+20)
		weight := cdnFloatValue(config["selection_weight"], 100)
		score := cdnGeoDistanceScore(nodeGeo, playerGeo) + cdnNetworkAffinityScore(nodeGeo, playerGeo) + loadPenalty + failureRate*2000 + float64(status.ProbeLatencyMillis)/5 - weight*2
		candidates = append(candidates, cdnCandidate{node: n, status: status, config: config, score: score})
	}
	if len(candidates) == 0 {
		return cdnCandidate{}, fmt.Errorf("no eligible CDN node")
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score == candidates[j].score {
			return candidates[i].node.ID < candidates[j].node.ID
		}
		return candidates[i].score < candidates[j].score
	})
	return candidates[0], nil
}

func cdnAssignedLoad(deliveries []store.CDNDelivery, reportedActive []string, now time.Time) int {
	active := make(map[string]struct{}, len(reportedActive))
	for _, id := range reportedActive {
		if id = strings.TrimSpace(id); id != "" {
			active[id] = struct{}{}
		}
	}
	for _, delivery := range deliveries {
		if !delivery.ExpiresAt.After(now) {
			continue
		}
		switch delivery.Status {
		case "started":
			active[delivery.ID] = struct{}{}
		case "reserved":
			if delivery.CreatedAt.Add(cdnReservationLoadWindow).After(now) {
				active[delivery.ID] = struct{}{}
			}
		}
	}
	return len(active)
}

func containsCDNID(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func effectiveCDNNodeGeo(config map[string]any, detected *identity.IPGeo) *identity.IPGeo {
	if !strings.EqualFold(stringValue(config["location_mode"], "auto"), "manual") {
		return detected
	}
	latitude, latitudeOK := cdnOptionalFloat(config["location_latitude"])
	longitude, longitudeOK := cdnOptionalFloat(config["location_longitude"])
	geo := &identity.IPGeo{
		IP:          "",
		CountryCode: strings.ToUpper(strings.TrimSpace(stringValue(config["location_country_code"], ""))),
		Locales: map[string]identity.IPGeoLocale{"en": {
			Country: strings.TrimSpace(stringValue(config["location_country"], "")),
			Region:  strings.TrimSpace(stringValue(config["location_region"], "")),
			City:    strings.TrimSpace(stringValue(config["location_city"], "")),
		}},
	}
	if detected != nil {
		geo.IP = detected.IP
		geo.ISP = detected.ISP
		geo.ASN = detected.ASN
	}
	if latitudeOK {
		geo.Latitude = &latitude
	}
	if longitudeOK {
		geo.Longitude = &longitude
	}
	return geo
}

func cdnNetworkAffinityScore(nodeGeo *identity.IPGeo, playerGeo *identity.IPGeo) float64 {
	if nodeGeo == nil || playerGeo == nil {
		return 0
	}
	nodeASN := strings.ToUpper(strings.TrimSpace(nodeGeo.ASN))
	playerASN := strings.ToUpper(strings.TrimSpace(playerGeo.ASN))
	if nodeASN != "" && nodeASN == playerASN {
		return -1500
	}
	nodeISP := strings.ToLower(strings.Join(strings.Fields(nodeGeo.ISP), " "))
	playerISP := strings.ToLower(strings.Join(strings.Fields(playerGeo.ISP), " "))
	if nodeISP != "" && nodeISP == playerISP {
		return -350
	}
	return 0
}

func cdnScopeAllows(config map[string]any, nodeGeo *identity.IPGeo, playerGeo *identity.IPGeo) bool {
	level := strings.ToLower(stringValue(config["scope_level"], "global"))
	if level == "global" {
		return true
	}
	if playerGeo == nil {
		return false
	}
	country := strings.ToUpper(strings.TrimSpace(stringValue(config["scope_country_code"], "")))
	if country == "" && nodeGeo != nil {
		country = strings.ToUpper(nodeGeo.CountryCode)
	}
	if country == "" || !strings.EqualFold(country, playerGeo.CountryCode) {
		return false
	}
	if level == "country" {
		return true
	}
	region := strings.TrimSpace(stringValue(config["scope_region"], ""))
	if region == "" {
		region = cdnGeoPlace(nodeGeo, "region")
	}
	if region == "" || !cdnGeoHasPlace(playerGeo, "region", region) {
		return false
	}
	if level == "region" {
		return true
	}
	city := strings.TrimSpace(stringValue(config["scope_city"], ""))
	if city == "" {
		city = cdnGeoPlace(nodeGeo, "city")
	}
	return city != "" && cdnGeoHasPlace(playerGeo, "city", city)
}

func cdnGeoDistanceScore(a *identity.IPGeo, b *identity.IPGeo) float64 {
	if a == nil || b == nil {
		return 5000
	}
	if a.Latitude != nil && a.Longitude != nil && b.Latitude != nil && b.Longitude != nil {
		return haversineKilometers(*a.Latitude, *a.Longitude, *b.Latitude, *b.Longitude)
	}
	if a.CountryCode != "" && strings.EqualFold(a.CountryCode, b.CountryCode) {
		if city := cdnGeoPlace(a, "city"); city != "" && cdnGeoHasPlace(b, "city", city) {
			return 10
		}
		if region := cdnGeoPlace(a, "region"); region != "" && cdnGeoHasPlace(b, "region", region) {
			return 100
		}
		return 1000
	}
	return 10000
}

func haversineKilometers(lat1 float64, lon1 float64, lat2 float64, lon2 float64) float64 {
	const earthRadiusKM = 6371.0
	toRadians := math.Pi / 180
	dLat := (lat2 - lat1) * toRadians
	dLon := (lon2 - lon1) * toRadians
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*toRadians)*math.Cos(lat2*toRadians)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return earthRadiusKM * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

func cdnGeoPlace(geo *identity.IPGeo, kind string) string {
	if geo == nil {
		return ""
	}
	for _, locale := range []string{"en", "zh-CN", "zh"} {
		value, ok := geo.Locales[locale]
		if !ok {
			continue
		}
		if kind == "city" && strings.TrimSpace(value.City) != "" {
			return strings.TrimSpace(value.City)
		}
		if kind == "region" && strings.TrimSpace(value.Region) != "" {
			return strings.TrimSpace(value.Region)
		}
	}
	for _, value := range geo.Locales {
		if kind == "city" && strings.TrimSpace(value.City) != "" {
			return strings.TrimSpace(value.City)
		}
		if kind == "region" && strings.TrimSpace(value.Region) != "" {
			return strings.TrimSpace(value.Region)
		}
	}
	return ""
}

func cdnGeoHasPlace(geo *identity.IPGeo, kind string, expected string) bool {
	if geo == nil {
		return false
	}
	for _, value := range geo.Locales {
		actual := value.Region
		if kind == "city" {
			actual = value.City
		}
		if strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(expected)) {
			return true
		}
	}
	return false
}

func (s *Server) handleNodeCDNDeliveryEvent(w http.ResponseWriter, r *http.Request) {
	n, nodeErr := s.requireNode(r)
	if nodeErr != nil {
		api.WriteError(w, nodeErr)
		return
	}
	if !node.IsCDN(n.Mode) {
		api.WriteError(w, api.NewError(http.StatusForbidden, "node.kind_forbidden", "only CDN nodes can report CDN deliveries"))
		return
	}
	var req cdnDeliveryEventRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		api.WriteError(w, err)
		return
	}
	delivery, err := s.store.GetCDNDelivery(r.Context(), strings.TrimSpace(req.DeliveryID))
	if err != nil || delivery.NodeID != n.ID {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.delivery_not_found", "CDN delivery not found"))
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status != "started" && status != "progress" && status != "completed" && status != "failed" {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.delivery_status_invalid", "invalid CDN delivery status"))
		return
	}
	now := time.Now().UTC()
	if delivery.Status == "completed" || delivery.Status == "failed" || delivery.Status == "expired" || delivery.Status == "cancelled" {
		api.WriteJSON(w, http.StatusOK, cdnDeliveryData(r.Context(), s.store, delivery), nil)
		return
	}
	if (status == "started" || status == "progress") && delivery.StartedAt == nil {
		delivery.StartedAt = &now
	}
	if status == "completed" || status == "failed" {
		delivery.CompletedAt = &now
	}
	if status == "progress" {
		delivery.Status = "started"
	} else {
		delivery.Status = status
	}
	delivery.BytesDelivered = max(delivery.BytesDelivered, req.BytesDelivered)
	delivery.LastError = truncateCDNError(req.Error)
	delivery, err = s.store.UpsertCDNDelivery(r.Context(), delivery)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "cdn.delivery_save_failed", "failed to record CDN delivery"))
		return
	}
	api.WriteJSON(w, http.StatusOK, cdnDeliveryData(r.Context(), s.store, delivery), nil)
}

func (s *Server) handleNodeDownstreamResourcePackStatus(w http.ResponseWriter, r *http.Request) {
	n, nodeErr := s.requireNode(r)
	if nodeErr != nil {
		api.WriteError(w, nodeErr)
		return
	}
	if !node.IsDownstreamVelocity(n.Mode) {
		api.WriteError(w, api.NewError(http.StatusForbidden, "node.kind_forbidden", "only downstream Velocity nodes can report resource-pack status"))
		return
	}
	var req downstreamResourcePackStatusRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		api.WriteError(w, err)
		return
	}
	delivery, err := s.store.GetCDNDelivery(r.Context(), strings.TrimSpace(req.DeliveryID))
	if err != nil || (n.ServerID != "" && delivery.ServerID != n.ServerID) {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.delivery_not_found", "CDN delivery not found"))
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if !validMinecraftResourcePackStatus(status) {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.client_status_invalid", "invalid resource-pack client status"))
		return
	}
	delivery.ClientStatus = status
	if clientResourcePackStatusTerminal(status) && delivery.CompletedAt == nil {
		now := time.Now().UTC()
		delivery.CompletedAt = &now
		if status == "successfully_loaded" {
			delivery.Status = "completed"
		} else if delivery.Status == "reserved" || delivery.Status == "started" {
			delivery.Status = "failed"
		}
	}
	delivery, err = s.store.UpsertCDNDelivery(r.Context(), delivery)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "cdn.delivery_save_failed", "failed to record resource-pack client status"))
		return
	}
	if status != "successfully_loaded" && status != "accepted" && status != "downloaded" {
		s.audit(r, audit.ActorNode, n.ID, audit.TargetPlayer, delivery.ProfileID, "cdn.client_status", map[string]any{
			"delivery_id": delivery.ID, "asset_id": delivery.AssetID, "status": status, "pack_id": strings.TrimSpace(req.PackID),
		})
	}
	api.WriteJSON(w, http.StatusOK, cdnDeliveryData(r.Context(), s.store, delivery), nil)
}

func validMinecraftResourcePackStatus(value string) bool {
	switch value {
	case "accepted", "declined", "downloaded", "successfully_loaded", "failed_download", "invalid_url", "failed_reload", "discarded":
		return true
	default:
		return false
	}
}

func clientResourcePackStatusTerminal(value string) bool {
	switch value {
	case "declined", "successfully_loaded", "failed_download", "invalid_url", "failed_reload", "discarded":
		return true
	default:
		return false
	}
}

func (s *Server) handleAdminCDNNodeDeliveries(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdminPermission(r, false, "nodes.read"); err != nil {
		api.WriteError(w, err)
		return
	}
	n, err := s.nodes.Get(r.Context(), r.PathValue("id"))
	if err != nil || !node.IsCDN(n.Mode) {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.node_not_found", "CDN node not found"))
		return
	}
	const limit = 200
	deliveries := s.store.ListCDNDeliveries(r.Context(), n.ID, limit)
	rows := make([]map[string]any, 0, len(deliveries))
	for _, delivery := range deliveries {
		rows = append(rows, cdnDeliveryData(r.Context(), s.store, delivery))
	}
	api.WriteJSON(w, http.StatusOK, rows, map[string]any{"returned": len(deliveries), "limit": limit})
}

func cdnDeliveryData(ctx context.Context, playerStore store.PlayerStore, delivery store.CDNDelivery) map[string]any {
	profileName := ""
	if profile, err := playerStore.GetProfileByID(ctx, delivery.ProfileID); err == nil {
		profileName = profile.ProtocolName
	}
	return map[string]any{
		"id": delivery.ID, "asset_id": delivery.AssetID, "node_id": delivery.NodeID, "passport_id": delivery.PassportID,
		"profile_id": delivery.ProfileID, "profile_name": profileName, "server_id": delivery.ServerID, "player_ip": delivery.PlayerIP,
		"player_geo": ipGeoData(delivery.PlayerGeo), "status": delivery.Status, "client_status": delivery.ClientStatus,
		"bytes_delivered": delivery.BytesDelivered, "last_error": delivery.LastError, "created_at": delivery.CreatedAt,
		"expires_at": delivery.ExpiresAt, "started_at": delivery.StartedAt, "completed_at": delivery.CompletedAt, "updated_at": delivery.UpdatedAt,
	}
}

func (s *Server) handleAdminProbeCDNNode(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdminPermission(r, true, "nodes.write"); err != nil {
		api.WriteError(w, err)
		return
	}
	n, err := s.nodes.Get(r.Context(), r.PathValue("id"))
	if err != nil || !node.IsCDN(n.Mode) {
		api.WriteError(w, api.NewError(http.StatusNotFound, "cdn.node_not_found", "CDN node not found"))
		return
	}
	status, probeErr := s.probeCDNNode(r.Context(), n)
	if probeErr != nil {
		api.WriteError(w, api.NewError(http.StatusBadGateway, "cdn.probe_failed", probeErr.Error()))
		return
	}
	manifestRevision, _ := s.currentCDNManifestRevision(r.Context())
	api.WriteJSON(w, http.StatusOK, cdnNodeStatusMap(status, s.nodeRuntimeConfig(r.Context(), n), manifestRevision), nil)
}

func (s *Server) probeCDNNode(ctx context.Context, n node.Node) (store.CDNNodeStatus, error) {
	if !node.IsCDN(n.Mode) {
		return store.CDNNodeStatus{}, fmt.Errorf("node is not a CDN node")
	}
	config := s.nodeRuntimeConfig(ctx, n)
	publicBase := strings.TrimRight(stringValue(config["public_base_url"], ""), "/")
	probePath := stringValue(config["health_probe_path"], "/healthz")
	status, err := s.store.GetCDNNodeStatus(ctx, n.ID)
	if err != nil {
		status, err = s.store.UpsertCDNNodeStatus(ctx, store.CDNNodeStatus{NodeID: n.ID, ReportedAt: time.Now().UTC()})
		if err != nil {
			return store.CDNNodeStatus{}, err
		}
	}
	now := time.Now().UTC()
	if publicBase == "" {
		message := "public base URL is not configured"
		status, err = s.store.UpdateCDNNodeProbeStatus(ctx, n.ID, false, 0, message, now)
		if err != nil {
			return status, err
		}
		return status, errors.New(message)
	}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, publicBase+probePath, nil)
	if requestErr != nil {
		status, err = s.store.UpdateCDNNodeProbeStatus(ctx, n.ID, false, 0, truncateCDNError(requestErr.Error()), now)
		if err != nil {
			return status, err
		}
		return status, requestErr
	}
	started := time.Now()
	response, requestErr := (&http.Client{Timeout: cdnDefaultProbeTimeout}).Do(request)
	latencyMillis := time.Since(started).Milliseconds()
	reachable := false
	if requestErr == nil {
		defer response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
			requestErr = fmt.Errorf("health probe returned HTTP %d", response.StatusCode)
		} else {
			reachable = true
			var health struct {
				Ready            bool   `json:"ready"`
				NodeID           string `json:"node_id"`
				ManifestRevision string `json:"manifest_revision"`
			}
			if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&health); err != nil {
				requestErr = fmt.Errorf("health probe returned invalid JSON: %w", err)
			} else if health.NodeID != n.ID {
				requestErr = fmt.Errorf("health probe node id mismatch")
			} else if currentRevision, revisionErr := s.currentCDNManifestRevision(ctx); revisionErr != nil {
				requestErr = fmt.Errorf("failed to determine current manifest revision: %w", revisionErr)
			} else if health.ManifestRevision != currentRevision {
				requestErr = fmt.Errorf("health probe manifest is not current")
			} else if !health.Ready {
				requestErr = fmt.Errorf("CDN endpoint is not ready")
			}
		}
	}
	probeError := ""
	if requestErr != nil {
		probeError = truncateCDNError(requestErr.Error())
	}
	status, saveErr := s.store.UpdateCDNNodeProbeStatus(ctx, n.ID, reachable, latencyMillis, probeError, now)
	if saveErr != nil {
		return status, saveErr
	}
	return status, requestErr
}

func (s *Server) startCDNMaintenanceLoop(ctx context.Context) {
	go func() {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				s.runCDNMaintenance(ctx)
				timer.Reset(cdnMaintenanceInterval)
			}
		}
	}()
}

func (s *Server) runCDNMaintenance(ctx context.Context) {
	now := time.Now().UTC()
	s.store.ExpireCDNDeliveries(ctx, now, "download ticket expired")
	s.store.DeleteCDNDeliveriesBefore(ctx, now.Add(-cdnDeliveryRetention))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, n := range s.nodes.List(ctx) {
		if !node.IsCDN(n.Mode) || n.Disabled {
			continue
		}
		config := s.nodeRuntimeConfig(ctx, n)
		probeInterval := time.Duration(intValue(config["health_probe_interval_seconds"], 30)) * time.Second
		if status, err := s.store.GetCDNNodeStatus(ctx, n.ID); err == nil && status.LastProbeAt != nil && now.Sub(*status.LastProbeAt) < probeInterval {
			continue
		}
		wg.Add(1)
		go func(current node.Node) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			probeCtx, cancel := context.WithTimeout(ctx, cdnDefaultProbeTimeout+time.Second)
			defer cancel()
			_, _ = s.probeCDNNode(probeCtx, current)
		}(n)
	}
	wg.Wait()
}

func (s *Server) cdnNodeStatusData(ctx context.Context, n node.Node) map[string]any {
	config := s.nodeRuntimeConfig(ctx, n)
	status, err := s.store.GetCDNNodeStatus(ctx, n.ID)
	if err != nil {
		status = store.CDNNodeStatus{NodeID: n.ID}
	}
	manifestRevision, _ := s.currentCDNManifestRevision(ctx)
	return cdnNodeStatusMap(status, config, manifestRevision)
}

func cdnNodeStatusMap(status store.CDNNodeStatus, config map[string]any, currentManifest string) map[string]any {
	total := status.CompletedTransfers + status.FailedTransfers
	successRate := 0.0
	if total > 0 {
		successRate = float64(status.CompletedTransfers) / float64(total)
	}
	probeFresh := status.LastProbeAt != nil && time.Since(*status.LastProbeAt) <= time.Duration(max(intValue(config["health_probe_interval_seconds"], 30)*3, 90))*time.Second
	heartbeatFresh := !status.ReportedAt.IsZero() && time.Since(status.ReportedAt) <= time.Duration(max(intValue(config["heartbeat_interval_seconds"], 60)*3, 90))*time.Second
	return map[string]any{
		"node_id": status.NodeID, "observed_ip": status.ObservedIP, "geo": ipGeoData(effectiveCDNNodeGeo(config, status.Geo)),
		"detected_geo": ipGeoData(status.Geo), "manifest_revision": status.ManifestRevision, "current_manifest_revision": currentManifest,
		"manifest_current": status.ManifestRevision == currentManifest, "cached_assets": status.CachedAssets,
		"cached_asset_ids": status.CachedAssetIDs, "cached_bytes": status.CachedBytes, "active_transfers": status.ActiveTransfers,
		"active_delivery_ids": status.ActiveDeliveryIDs, "egress_bytes_per_second": status.EgressBytesPerSecond,
		"completed_transfers": status.CompletedTransfers, "failed_transfers": status.FailedTransfers, "success_rate": successRate,
		"last_sync_at": status.LastSyncAt, "last_sync_error": status.LastSyncError, "reachable": status.Reachable && probeFresh,
		"probe_latency_millis": status.ProbeLatencyMillis, "probe_error": status.ProbeError, "last_probe_at": status.LastProbeAt,
		"heartbeat_fresh": heartbeatFresh, "reported_at": status.ReportedAt, "updated_at": status.UpdatedAt,
		"ready": boolValue(config["serving_enabled"], true) && heartbeatFresh && status.Reachable && probeFresh && status.ProbeError == "" && status.ManifestRevision == currentManifest && status.LastSyncError == "",
	}
}

func (s *Server) cdnAssetData(ctx context.Context, asset store.CDNAsset) map[string]any {
	usedBy := make([]map[string]any, 0)
	for _, server := range s.store.ListDownstreamServers(ctx) {
		for _, pack := range store.DownstreamTargetFromServer(server).ResourcePacks {
			if isCDNResourcePack(pack) && stringValue(pack["asset_id"], "") == asset.ID {
				usedBy = append(usedBy, map[string]any{"id": server.ID, "slug": server.Slug, "display_name": server.DisplayName})
				break
			}
		}
	}
	return map[string]any{
		"id": asset.ID, "name": asset.Name, "filename": asset.Filename, "content_type": asset.ContentType,
		"size_bytes": asset.SizeBytes, "sha1": asset.SHA1, "sha256": asset.SHA256, "used_by": usedBy,
		"created_at": asset.CreatedAt, "updated_at": asset.UpdatedAt,
	}
}

func (s *Server) removeCDNAssetReferences(ctx context.Context, assetID string) int {
	removed := 0
	for _, server := range s.store.ListDownstreamServers(ctx) {
		target := store.DownstreamTargetFromServer(server)
		kept := make([]map[string]any, 0, len(target.ResourcePacks))
		changed := false
		for _, pack := range target.ResourcePacks {
			if isCDNResourcePack(pack) && stringValue(pack["asset_id"], "") == assetID {
				removed++
				changed = true
				continue
			}
			kept = append(kept, pack)
		}
		if !changed {
			continue
		}
		server.PortalConfig["resource_packs"] = kept
		_, _ = s.store.UpsertDownstreamServer(ctx, server)
	}
	return removed
}

func (s *Server) cdnRuntimeConfig(n node.Node, communication nodeCommunicationSettings) map[string]any {
	raw := defaultCDNRuntimeConfig()
	mergeRuntimeConfig(raw, n.RuntimeConfig, []string{
		"public_base_url", "serving_enabled", "sync_interval_seconds", "health_probe_interval_seconds", "health_probe_path",
		"sync_download_timeout_seconds",
		"max_concurrent_transfers", "max_bandwidth_mbps", "per_transfer_bandwidth_mbps", "selection_weight", "ticket_ttl_seconds",
		"scope_level", "scope_country_code", "scope_region", "scope_city", "location_mode", "location_country_code",
		"location_country", "location_region", "location_city", "location_latitude", "location_longitude",
	})
	normalized, err := normalizeCDNRuntimeConfig(raw)
	if err != nil {
		normalized = defaultCDNRuntimeConfig()
	}
	normalized["node_name"] = strings.TrimSpace(n.Name)
	normalized["heartbeat_interval_seconds"] = communication.HeartbeatIntervalSeconds
	normalized["websocket_enabled"] = communication.WebSocketEnabled
	normalized["websocket_reconnect_min_seconds"] = communication.WebSocketReconnectMinSeconds
	normalized["websocket_reconnect_max_seconds"] = communication.WebSocketReconnectMaxSeconds
	normalized["websocket_ping_interval_seconds"] = communication.WebSocketPingIntervalSeconds
	return normalized
}

func defaultCDNRuntimeConfig() map[string]any {
	return map[string]any{
		"public_base_url": "", "serving_enabled": true, "sync_interval_seconds": 30,
		"sync_download_timeout_seconds": 3600, "health_probe_interval_seconds": 30, "health_probe_path": "/healthz", "max_concurrent_transfers": 0,
		"max_bandwidth_mbps": float64(0), "per_transfer_bandwidth_mbps": float64(0), "selection_weight": 100,
		"ticket_ttl_seconds": int(cdnDefaultTicketTTL / time.Second), "scope_level": "global", "scope_country_code": "",
		"scope_region": "", "scope_city": "", "location_mode": "auto", "location_country_code": "",
		"location_country": "", "location_region": "", "location_city": "", "location_latitude": nil, "location_longitude": nil,
	}
}

func normalizeCDNRuntimeConfig(input map[string]any) (map[string]any, error) {
	out := defaultCDNRuntimeConfig()
	if input == nil {
		return out, nil
	}
	publicBase := strings.TrimRight(strings.TrimSpace(stringValue(input["public_base_url"], "")), "/")
	if publicBase != "" {
		parsed, err := url.Parse(publicBase)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("public base URL must be an HTTP(S) origin without credentials, query, or fragment")
		}
	}
	out["public_base_url"] = publicBase
	out["serving_enabled"] = boolValue(input["serving_enabled"], true)
	out["sync_interval_seconds"] = clampInt(intValue(input["sync_interval_seconds"], 30), 5, 3600)
	out["sync_download_timeout_seconds"] = clampInt(intValue(input["sync_download_timeout_seconds"], 3600), 60, 86400)
	out["health_probe_interval_seconds"] = clampInt(intValue(input["health_probe_interval_seconds"], 30), 10, 600)
	probePath := strings.TrimSpace(stringValue(input["health_probe_path"], "/healthz"))
	if !strings.HasPrefix(probePath, "/") || strings.ContainsAny(probePath, "?#") {
		return nil, fmt.Errorf("health probe path must be an absolute path without query or fragment")
	}
	out["health_probe_path"] = probePath
	out["max_concurrent_transfers"] = clampInt(intValue(input["max_concurrent_transfers"], 0), 0, 100000)
	for _, key := range []string{"max_bandwidth_mbps", "per_transfer_bandwidth_mbps"} {
		value := cdnFloatValue(input[key], 0)
		if value < 0 || value > 1000000 {
			return nil, fmt.Errorf("%s must be between 0 and 1000000", key)
		}
		out[key] = value
	}
	out["selection_weight"] = clampInt(intValue(input["selection_weight"], 100), 1, 1000)
	out["ticket_ttl_seconds"] = clampInt(intValue(input["ticket_ttl_seconds"], int(cdnDefaultTicketTTL/time.Second)), 60, 3600)
	scopeLevel := strings.ToLower(strings.TrimSpace(stringValue(input["scope_level"], "global")))
	if scopeLevel != "global" && scopeLevel != "country" && scopeLevel != "region" && scopeLevel != "city" {
		return nil, fmt.Errorf("scope level must be global, country, region, or city")
	}
	out["scope_level"] = scopeLevel
	locationMode := strings.ToLower(strings.TrimSpace(stringValue(input["location_mode"], "auto")))
	if locationMode != "auto" && locationMode != "manual" {
		return nil, fmt.Errorf("location mode must be auto or manual")
	}
	out["location_mode"] = locationMode
	for _, key := range []string{"scope_region", "scope_city", "location_country", "location_region", "location_city"} {
		out[key] = strings.TrimSpace(stringValue(input[key], ""))
	}
	for _, key := range []string{"scope_country_code", "location_country_code"} {
		value := strings.ToUpper(strings.TrimSpace(stringValue(input[key], "")))
		if value != "" && len(value) != 2 {
			return nil, fmt.Errorf("%s must be a two-letter country code", key)
		}
		out[key] = value
	}
	if value, ok := cdnOptionalFloat(input["location_latitude"]); ok {
		if value < -90 || value > 90 {
			return nil, fmt.Errorf("location latitude must be between -90 and 90")
		}
		out["location_latitude"] = value
	}
	if value, ok := cdnOptionalFloat(input["location_longitude"]); ok {
		if value < -180 || value > 180 {
			return nil, fmt.Errorf("location longitude must be between -180 and 180")
		}
		out["location_longitude"] = value
	}
	return out, nil
}

func cdnFloatValue(value any, fallback float64) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case json.Number:
		if parsed, err := typed.Float64(); err == nil {
			return parsed
		}
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
			return parsed
		}
	}
	return fallback
}

func cdnOptionalFloat(value any) (float64, bool) {
	if value == nil {
		return 0, false
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
		return 0, false
	}
	parsed := cdnFloatValue(value, math.NaN())
	return parsed, !math.IsNaN(parsed)
}
