package server

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/RoselleMC/authman/core/internal/api"
	"github.com/RoselleMC/authman/core/internal/audit"
	"github.com/RoselleMC/authman/core/internal/store"
)

type downstreamResourcePackRequest struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	URL    string `json:"url"`
	Hash   string `json:"hash"`
	Prompt string `json:"prompt"`
}

func (s *Server) handleAdminDownstreamResourcePacks(w http.ResponseWriter, r *http.Request) {
	if _, authErr := s.requireAdmin(r, false); authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	server, err := s.store.GetDownstreamServer(r.Context(), strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.not_found", "server not found"))
		return
	}
	api.WriteJSON(w, http.StatusOK, s.downstreamResourcePackRows(r.Context(), server), nil)
}

func (s *Server) handleAdminUpsertDownstreamResourcePack(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdmin(r, true)
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	serverID := strings.TrimSpace(r.PathValue("id"))
	packID, err := validateDownstreamResourcePackID(r.PathValue("packID"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "server.resource_pack_id_invalid", err.Error()))
		return
	}
	var req downstreamResourcePackRequest
	if decodeErr := api.DecodeJSON(r, &req); decodeErr != nil {
		api.WriteError(w, decodeErr)
		return
	}

	s.resourcePackMu.Lock()
	defer s.resourcePackMu.Unlock()
	server, err := s.store.GetDownstreamServer(r.Context(), serverID)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.not_found", "server not found"))
		return
	}
	packs := store.DownstreamTargetFromServer(server).ResourcePacks
	index, previous := findDownstreamResourcePack(packs, packID)
	pack, packErr := s.resourcePackFromRequest(r.Context(), packID, req, previous)
	if packErr != nil {
		api.WriteError(w, packErr)
		return
	}
	oldAssetID := cdnAssetID(previous)
	server.PortalConfig["resource_packs"] = upsertDownstreamResourcePack(packs, index, pack)
	server, err = s.store.UpsertDownstreamServer(r.Context(), server)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "server.save_failed", "failed to save resource pack"))
		return
	}
	if oldAssetID != "" && oldAssetID != cdnAssetID(pack) {
		s.deleteCDNAssetIfUnreferencedLocked(r.Context(), oldAssetID, "resource-pack entry changed")
	}
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetDownstreamServer, server.ID, "server.resource_pack.upsert", map[string]any{
		"pack_id": packID, "source": stringValue(pack["source"], "external"),
	})
	s.pushAllNodeSync(r.Context(), "server.resource_pack.upsert")
	api.WriteJSON(w, http.StatusOK, s.downstreamServerData(r.Context(), server), nil)
}

func (s *Server) handleAdminUploadDownstreamResourcePack(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdmin(r, true)
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	serverID := strings.TrimSpace(r.PathValue("id"))
	packID, err := validateDownstreamResourcePackID(r.PathValue("packID"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "server.resource_pack_id_invalid", err.Error()))
		return
	}
	if _, err := s.store.GetDownstreamServer(r.Context(), serverID); err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.not_found", "server not found"))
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
	name := strings.TrimSpace(r.FormValue("name"))
	prompt := strings.TrimSpace(r.FormValue("prompt"))
	if err := validateResourcePackText(name, prompt); err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "server.resource_pack_invalid", err.Error()))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_file_required", "resource-pack file is required"))
		return
	}
	defer file.Close()
	asset, err := s.storeCDNAssetUpload(r.Context(), file, header, name)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "cdn.asset_invalid", err.Error()))
		return
	}
	if name == "" {
		name = asset.Name
	}

	s.resourcePackMu.Lock()
	defer s.resourcePackMu.Unlock()
	server, err := s.store.GetDownstreamServer(r.Context(), serverID)
	if err != nil {
		s.deleteCDNAssetRecord(r.Context(), asset.ID, "resource-pack upload rolled back")
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.not_found", "server not found"))
		return
	}
	packs := store.DownstreamTargetFromServer(server).ResourcePacks
	index, previous := findDownstreamResourcePack(packs, packID)
	pack := map[string]any{"id": packID, "name": name, "source": "cdn", "asset_id": asset.ID, "prompt": prompt}
	server.PortalConfig["resource_packs"] = upsertDownstreamResourcePack(packs, index, pack)
	server, err = s.store.UpsertDownstreamServer(r.Context(), server)
	if err != nil {
		s.deleteCDNAssetRecord(r.Context(), asset.ID, "resource-pack upload rolled back")
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "server.save_failed", "failed to save resource pack"))
		return
	}
	if oldAssetID := cdnAssetID(previous); oldAssetID != "" && oldAssetID != asset.ID {
		s.deleteCDNAssetIfUnreferencedLocked(r.Context(), oldAssetID, "resource-pack file replaced")
	}
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetDownstreamServer, server.ID, "server.resource_pack.file", map[string]any{
		"pack_id": packID, "asset_id": asset.ID, "filename": asset.Filename, "size_bytes": asset.SizeBytes, "sha256": asset.SHA256,
	})
	s.pushAllNodeSync(r.Context(), "server.resource_pack.file")
	api.WriteJSON(w, http.StatusOK, s.downstreamServerData(r.Context(), server), nil)
}

func (s *Server) handleAdminDeleteDownstreamResourcePack(w http.ResponseWriter, r *http.Request) {
	session, authErr := s.requireAdmin(r, true)
	if authErr != nil {
		api.WriteError(w, authErr)
		return
	}
	serverID := strings.TrimSpace(r.PathValue("id"))
	packID, err := validateDownstreamResourcePackID(r.PathValue("packID"))
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusBadRequest, "server.resource_pack_id_invalid", err.Error()))
		return
	}

	s.resourcePackMu.Lock()
	defer s.resourcePackMu.Unlock()
	server, err := s.store.GetDownstreamServer(r.Context(), serverID)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.not_found", "server not found"))
		return
	}
	packs := store.DownstreamTargetFromServer(server).ResourcePacks
	index, previous := findDownstreamResourcePack(packs, packID)
	if index < 0 {
		api.WriteError(w, api.NewError(http.StatusNotFound, "server.resource_pack_not_found", "resource pack not found"))
		return
	}
	server.PortalConfig["resource_packs"] = append(append([]map[string]any{}, packs[:index]...), packs[index+1:]...)
	server, err = s.store.UpsertDownstreamServer(r.Context(), server)
	if err != nil {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "server.save_failed", "failed to delete resource pack"))
		return
	}
	if assetID := cdnAssetID(previous); assetID != "" {
		s.deleteCDNAssetIfUnreferencedLocked(r.Context(), assetID, "resource-pack entry deleted")
	}
	s.audit(r, audit.ActorAdmin, session.SubjectID, audit.TargetDownstreamServer, server.ID, "server.resource_pack.delete", map[string]any{"pack_id": packID})
	s.pushAllNodeSync(r.Context(), "server.resource_pack.delete")
	api.WriteJSON(w, http.StatusOK, s.downstreamServerData(r.Context(), server), nil)
}

func (s *Server) resourcePackFromRequest(ctx context.Context, id string, req downstreamResourcePackRequest, previous map[string]any) (map[string]any, *api.Error) {
	name := strings.TrimSpace(req.Name)
	prompt := strings.TrimSpace(req.Prompt)
	if err := validateResourcePackText(name, prompt); err != nil {
		return nil, api.NewError(http.StatusBadRequest, "server.resource_pack_invalid", err.Error())
	}
	source := strings.ToLower(strings.TrimSpace(req.Source))
	if source == "cdn" {
		assetID := cdnAssetID(previous)
		if assetID == "" {
			return nil, api.NewError(http.StatusBadRequest, "server.resource_pack_file_required", "upload a resource-pack file for this entry")
		}
		asset, err := s.store.GetCDNAsset(ctx, assetID)
		if err != nil {
			return nil, api.NewError(http.StatusBadRequest, "cdn.asset_not_found", "resource-pack file is unavailable; upload it again")
		}
		if name == "" {
			name = asset.Name
		}
		return map[string]any{"id": id, "name": name, "source": "cdn", "asset_id": assetID, "prompt": prompt}, nil
	}
	if source != "" && source != "external" {
		return nil, api.NewError(http.StatusBadRequest, "server.resource_pack_source_invalid", "resource-pack source must be external or cdn")
	}
	externalURL := strings.TrimSpace(req.URL)
	parsed, err := url.Parse(externalURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, api.NewError(http.StatusBadRequest, "server.resource_pack_url_invalid", "resource-pack URL must be an HTTP(S) URL without credentials")
	}
	hash := strings.ToLower(strings.TrimSpace(req.Hash))
	if hash != "" {
		decoded, err := hex.DecodeString(hash)
		if err != nil || len(decoded) != 20 {
			return nil, api.NewError(http.StatusBadRequest, "server.resource_pack_hash_invalid", "resource-pack SHA-1 must contain 40 hexadecimal characters")
		}
	}
	return map[string]any{"id": id, "name": name, "source": "external", "url": externalURL, "hash": hash, "prompt": prompt}, nil
}

func validateResourcePackText(name string, prompt string) error {
	if len([]rune(name)) > 200 {
		return fmt.Errorf("resource-pack name is too long")
	}
	if len([]rune(prompt)) > 2048 {
		return fmt.Errorf("resource-pack prompt is too long")
	}
	return nil
}

func validateDownstreamResourcePackID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > 128 {
		return "", fmt.Errorf("resource-pack id must contain 1-128 characters")
	}
	for _, ch := range id {
		if unicode.IsLetter(ch) || unicode.IsDigit(ch) || ch == '-' || ch == '_' || ch == '.' {
			continue
		}
		return "", fmt.Errorf("resource-pack id contains unsupported characters")
	}
	return id, nil
}

func findDownstreamResourcePack(packs []map[string]any, id string) (int, map[string]any) {
	for index, pack := range packs {
		if strings.TrimSpace(stringValue(pack["id"], "")) == id {
			return index, cloneAnyMap(pack)
		}
	}
	return -1, nil
}

func upsertDownstreamResourcePack(packs []map[string]any, index int, pack map[string]any) []map[string]any {
	out := append([]map[string]any{}, packs...)
	if index < 0 {
		return append(out, pack)
	}
	out[index] = pack
	return out
}

func cdnAssetID(pack map[string]any) string {
	if pack == nil || !isCDNResourcePack(pack) {
		return ""
	}
	return strings.TrimSpace(stringValue(pack["asset_id"], ""))
}

func (s *Server) downstreamResourcePackRows(ctx context.Context, server store.DownstreamServer) []map[string]any {
	rows := make([]map[string]any, 0)
	for _, raw := range store.DownstreamTargetFromServer(server).ResourcePacks {
		pack := cloneAnyMap(raw)
		if assetID := cdnAssetID(pack); assetID != "" {
			if asset, err := s.store.GetCDNAsset(ctx, assetID); err == nil {
				pack["asset"] = cdnAssetSummary(asset)
			}
		}
		rows = append(rows, pack)
	}
	return rows
}

func cdnAssetSummary(asset store.CDNAsset) map[string]any {
	return map[string]any{
		"id": asset.ID, "name": asset.Name, "filename": asset.Filename, "content_type": asset.ContentType,
		"size_bytes": asset.SizeBytes, "sha1": asset.SHA1, "sha256": asset.SHA256,
		"created_at": asset.CreatedAt, "updated_at": asset.UpdatedAt,
	}
}

func cdnAssetIDsFromServer(server store.DownstreamServer) []string {
	seen := map[string]struct{}{}
	ids := make([]string, 0)
	for _, pack := range store.DownstreamTargetFromServer(server).ResourcePacks {
		id := cdnAssetID(pack)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func (s *Server) referencedCDNAssets(ctx context.Context) []store.CDNAsset {
	referenced := map[string]struct{}{}
	for _, server := range s.store.ListDownstreamServers(ctx) {
		for _, id := range cdnAssetIDsFromServer(server) {
			referenced[id] = struct{}{}
		}
	}
	assets := make([]store.CDNAsset, 0, len(referenced))
	for _, asset := range s.store.ListCDNAssets(ctx) {
		if _, ok := referenced[asset.ID]; ok {
			assets = append(assets, asset)
		}
	}
	return assets
}

func (s *Server) deleteCDNAssetIfUnreferencedLocked(ctx context.Context, assetID string, reason string) bool {
	assetID = strings.TrimSpace(assetID)
	if assetID == "" {
		return false
	}
	for _, server := range s.store.ListDownstreamServers(ctx) {
		for _, current := range cdnAssetIDsFromServer(server) {
			if current == assetID {
				return false
			}
		}
	}
	return s.deleteCDNAssetRecord(ctx, assetID, reason)
}

func (s *Server) deleteCDNAssetRecord(ctx context.Context, assetID string, reason string) bool {
	asset, err := s.store.GetCDNAsset(ctx, assetID)
	if err != nil {
		return false
	}
	if _, err := s.store.DeleteCDNAsset(ctx, asset.ID, reason, time.Now().UTC()); err != nil {
		return false
	}
	_ = os.Remove(filepath.Join(s.cfg.FileDataDir, filepath.Base(asset.StorageFilename)))
	return true
}
