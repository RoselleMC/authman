package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoselleMC/authman/core/internal/config"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/node"
	"github.com/RoselleMC/authman/core/internal/store"
)

func TestCDNManifestRevisionIsDeterministic(t *testing.T) {
	a := store.CDNAsset{ID: "a", SHA256: strings.Repeat("a", 64), SizeBytes: 10}
	b := store.CDNAsset{ID: "b", SHA256: strings.Repeat("b", 64), SizeBytes: 20}
	verifyKey := []byte("test signing key")
	if first, second := cdnManifestRevision([]store.CDNAsset{a, b}, verifyKey), cdnManifestRevision([]store.CDNAsset{b, a}, verifyKey); first != second {
		t.Fatalf("revision depends on input order: %q != %q", first, second)
	}
	if first, changed := cdnManifestRevision([]store.CDNAsset{a, b}, verifyKey), cdnManifestRevision([]store.CDNAsset{a, {ID: "b", SHA256: b.SHA256, SizeBytes: 21}}, verifyKey); first == changed {
		t.Fatal("revision did not change with asset metadata")
	}
	if first, changed := cdnManifestRevision([]store.CDNAsset{a, b}, verifyKey), cdnManifestRevision([]store.CDNAsset{a, b}, []byte("rotated key")); first == changed {
		t.Fatal("revision did not change with the ticket verification key")
	}
}

func TestCDNSigningKeyReloadsAfterRotation(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	srv := New(Options{Store: mem, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	_, original, err := srv.cdnSigningKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rotatedPublic, rotatedPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.SetSystemSetting(ctx, cdnSigningSettingKey, map[string]any{
		"version": 2, "private_key": base64.RawStdEncoding.EncodeToString(rotatedPrivate), "public_key": base64.RawStdEncoding.EncodeToString(rotatedPublic),
	}); err != nil {
		t.Fatal(err)
	}
	_, current, err := srv.cdnSigningKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(original, current) || !bytes.Equal(current, rotatedPublic) {
		t.Fatal("Core continued using the pre-rotation CDN signing key")
	}
}

func TestCDNSigningKeyCreationConvergesAcrossCoreInstances(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	const instances = 16
	keys := make(chan []byte, instances)
	errs := make(chan error, instances)
	var group sync.WaitGroup
	for range instances {
		group.Add(1)
		go func() {
			defer group.Done()
			srv := New(Options{Store: mem, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			_, publicKey, err := srv.cdnSigningKeys(ctx)
			if err != nil {
				errs <- err
				return
			}
			keys <- append([]byte(nil), publicKey...)
		}()
	}
	group.Wait()
	close(keys)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var expected []byte
	for key := range keys {
		if expected == nil {
			expected = key
			continue
		}
		if !bytes.Equal(expected, key) {
			t.Fatal("concurrently starting Core instances did not converge on one CDN signing key")
		}
	}
}

func TestValidateResourcePackZIP(t *testing.T) {
	tests := []struct {
		name    string
		entry   string
		content string
		valid   bool
	}{
		{name: "valid", entry: "pack.mcmeta", content: `{"pack":{"pack_format":34,"description":"Authman test"}}`, valid: true},
		{name: "invalid json", entry: "pack.mcmeta", content: `{`, valid: false},
		{name: "missing pack object", entry: "pack.mcmeta", content: `{"description":"test"}`, valid: false},
		{name: "nested metadata", entry: "nested/pack.mcmeta", content: `{"pack":{}}`, valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pack.zip")
			file, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			archive := zip.NewWriter(file)
			entry, err := archive.Create(test.entry)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := entry.Write([]byte(test.content)); err != nil {
				t.Fatal(err)
			}
			if err := archive.Close(); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			err = validateResourcePackZIP(path)
			if (err == nil) != test.valid {
				t.Fatalf("valid = %t, err = %v", err == nil, err)
			}
		})
	}
}

func TestNormalizeCDNRuntimeConfig(t *testing.T) {
	config, err := normalizeCDNRuntimeConfig(map[string]any{
		"public_base_url": "https://cdn.example.test/edge/", "scope_level": "country", "scope_country_code": "au",
		"max_concurrent_transfers": 12, "max_bandwidth_mbps": 250.5, "per_transfer_bandwidth_mbps": 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if config["public_base_url"] != "https://cdn.example.test/edge" || config["scope_country_code"] != "AU" || config["max_concurrent_transfers"] != 12 {
		t.Fatalf("unexpected normalized config: %#v", config)
	}
	invalid := []map[string]any{
		{"public_base_url": "ftp://cdn.example.test"},
		{"scope_level": "continent"},
		{"scope_country_code": "AUS"},
		{"location_latitude": 91},
		{"max_bandwidth_mbps": -1},
	}
	for _, input := range invalid {
		if _, err := normalizeCDNRuntimeConfig(input); err == nil {
			t.Fatalf("invalid config accepted: %#v", input)
		}
	}
}

func TestCDNScopeAndDistance(t *testing.T) {
	sydneyLat, sydneyLon := -33.8688, 151.2093
	melbourneLat, melbourneLon := -37.8136, 144.9631
	sydney := &identity.IPGeo{CountryCode: "AU", Latitude: &sydneyLat, Longitude: &sydneyLon, Locales: map[string]identity.IPGeoLocale{"en": {Region: "New South Wales", City: "Sydney"}}}
	melbourne := &identity.IPGeo{CountryCode: "AU", Latitude: &melbourneLat, Longitude: &melbourneLon, Locales: map[string]identity.IPGeoLocale{"en": {Region: "Victoria", City: "Melbourne"}}}
	if !cdnScopeAllows(map[string]any{"scope_level": "country", "scope_country_code": "AU"}, sydney, melbourne) {
		t.Fatal("same-country player was rejected")
	}
	if cdnScopeAllows(map[string]any{"scope_level": "region", "scope_country_code": "AU", "scope_region": "New South Wales"}, sydney, melbourne) {
		t.Fatal("out-of-region player was accepted")
	}
	distance := cdnGeoDistanceScore(sydney, melbourne)
	if distance < 600 || distance > 900 {
		t.Fatalf("Sydney-Melbourne distance = %.2f km", distance)
	}
}

func TestCDNNetworkAffinityPrefersSameASN(t *testing.T) {
	player := &identity.IPGeo{ASN: "AS13335", ISP: "Cloudflare, Inc."}
	if score := cdnNetworkAffinityScore(&identity.IPGeo{ASN: "as13335", ISP: "Different"}, player); score != -1500 {
		t.Fatalf("same-ASN score = %.0f, want -1500", score)
	}
	if score := cdnNetworkAffinityScore(&identity.IPGeo{ASN: "AS64500", ISP: "  CLOUDFLARE,   INC. "}, player); score != -350 {
		t.Fatalf("same-operator score = %.0f, want -350", score)
	}
	if score := cdnNetworkAffinityScore(&identity.IPGeo{ASN: "AS64500", ISP: "Another Network"}, player); score != 0 {
		t.Fatalf("unrelated network score = %.0f, want 0", score)
	}
}

func TestCDNManualLocationPreservesDetectedNetworkIdentity(t *testing.T) {
	detected := &identity.IPGeo{IP: "1.1.1.1", ASN: "AS13335", ISP: "Cloudflare, Inc."}
	geo := effectiveCDNNodeGeo(map[string]any{
		"location_mode": "manual", "location_country_code": "AU", "location_country": "Australia",
		"location_region": "New South Wales", "location_city": "Sydney", "location_latitude": -33.86, "location_longitude": 151.20,
	}, detected)
	if geo == nil || geo.CountryCode != "AU" || geo.ASN != detected.ASN || geo.ISP != detected.ISP || geo.IP != detected.IP {
		t.Fatalf("manual location lost detected network identity: %#v", geo)
	}
}

func TestCDNManifestIncludesOnlyReferencedAssets(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	referenced, err := mem.UpsertCDNAsset(ctx, store.CDNAsset{ID: "asset-used", Name: "Used"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.UpsertCDNAsset(ctx, store.CDNAsset{ID: "asset-orphan", Name: "Orphan"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.UpsertDownstreamServer(ctx, store.DownstreamServer{
		ID: "server-1", Slug: "server-1", DisplayName: "Server",
		PortalConfig: map[string]any{"resource_packs": []map[string]any{{"id": "pack-1", "source": "cdn", "asset_id": referenced.ID}}},
	}); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Store: mem, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	assets := srv.referencedCDNAssets(ctx)
	if len(assets) != 1 || assets[0].ID != referenced.ID {
		t.Fatalf("referenced assets = %#v, want only %q", assets, referenced.ID)
	}
}

func TestDownstreamResourcePackFileLifecycle(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	if _, err := mem.UpsertDownstreamServer(ctx, store.DownstreamServer{ID: "server-1", Slug: "server-1", DisplayName: "Server"}); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	srv := New(Options{
		Config: config.Config{HTTPAddr: ":0", PublicBaseURL: "http://example.test", AdminUsername: "admin", AdminPassword: "correct admin password", FileDataDir: dataDir},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Store: mem,
	})
	cookie, csrf := adminLogin(t, srv)

	created := requestResourcePackUpload(t, srv, "/api/admin/downstream-servers/server-1/resource-packs/pack-1/file", "first.zip", "First", resourcePackArchive(t, "first"), cookie, csrf)
	if created.Code != http.StatusOK {
		t.Fatalf("create status = %d body=%s", created.Code, created.Body.String())
	}
	assets := mem.ListCDNAssets(ctx)
	if len(assets) != 1 {
		t.Fatalf("assets after create = %d, want 1", len(assets))
	}
	oldPath := filepath.Join(dataDir, assets[0].StorageFilename)
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("uploaded file missing: %v", err)
	}

	listed := requestJSONWithSession(t, srv, http.MethodGet, "/api/admin/downstream-servers/server-1/resource-packs", "", cookie, csrf)
	if listed.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", listed.Code, listed.Body.String())
	}
	var envelope struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Data) != 1 || envelope.Data[0]["asset"] == nil {
		t.Fatalf("resource pack metadata missing asset: %#v", envelope.Data)
	}

	replaced := requestResourcePackUpload(t, srv, "/api/admin/downstream-servers/server-1/resource-packs/pack-1/file", "second.zip", "Second", resourcePackArchive(t, "second"), cookie, csrf)
	if replaced.Code != http.StatusOK {
		t.Fatalf("replace status = %d body=%s", replaced.Code, replaced.Body.String())
	}
	assets = mem.ListCDNAssets(ctx)
	if len(assets) != 1 || assets[0].Filename != "second.zip" {
		t.Fatalf("assets after replacement = %#v", assets)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("replaced file was not removed, stat err = %v", err)
	}

	deleted := requestJSONWithSession(t, srv, http.MethodDelete, "/api/admin/downstream-servers/server-1/resource-packs/pack-1", "", cookie, csrf)
	if deleted.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", deleted.Code, deleted.Body.String())
	}
	if assets = mem.ListCDNAssets(ctx); len(assets) != 0 {
		t.Fatalf("assets after delete = %#v", assets)
	}
	if packs := store.DownstreamTargetFromServer(mustDownstreamServer(t, mem, "server-1")).ResourcePacks; len(packs) != 0 {
		t.Fatalf("resource packs after delete = %#v", packs)
	}
}

func requestResourcePackUpload(t *testing.T, srv *Server, path string, filename string, name string, content []byte, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("name", name); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set(csrfHeader, csrf)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func resourcePackArchive(t *testing.T, description string) []byte {
	t.Helper()
	var body bytes.Buffer
	archive := zip.NewWriter(&body)
	entry, err := archive.Create("pack.mcmeta")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write([]byte(`{"pack":{"pack_format":34,"description":` + strconv.Quote(description) + `}}`)); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return body.Bytes()
}

func mustDownstreamServer(t *testing.T, mem *store.Memory, id string) store.DownstreamServer {
	t.Helper()
	server, err := mem.GetDownstreamServer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestCDNSchedulerReservesCapacityBetweenHeartbeats(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	nodes := node.NewRegistry()
	now := time.Now().UTC()
	asset, err := mem.UpsertCDNAsset(ctx, store.CDNAsset{ID: "asset-1", Name: "Pack", Filename: "pack.zip", SizeBytes: 10, SHA1: strings.Repeat("1", 40), SHA256: strings.Repeat("2", 64)})
	if err != nil {
		t.Fatal(err)
	}
	created := make([]node.Node, 0, 2)
	for _, publicURL := range []string{"https://cdn-a.example.test", "https://cdn-b.example.test"} {
		n, token, err := nodes.CreateKind(ctx, "edge", "cdn", now)
		if err != nil {
			t.Fatal(err)
		}
		n, err = nodes.Update(ctx, n.ID, n.Name, map[string]any{"public_base_url": publicURL, "max_concurrent_transfers": 1})
		if err != nil {
			t.Fatal(err)
		}
		n, err = nodes.Heartbeat(ctx, token, node.HeartbeatMetadata{}, now)
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, n)
	}
	srv := New(Options{Store: mem, Nodes: nodes, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	revision, err := srv.currentCDNManifestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range created {
		probeAt := now
		if _, err := mem.UpsertCDNNodeStatus(ctx, store.CDNNodeStatus{
			NodeID: n.ID, ManifestRevision: revision, CachedAssets: 1, CachedAssetIDs: []string{asset.ID}, Reachable: true,
			LastProbeAt: &probeAt, ReportedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	target := store.DownstreamTarget{
		ServerID: "survival", ResourcePackEnabled: true, ResourcePackRequired: true,
		ResourcePacks: []map[string]any{{"id": "pack-1", "source": "cdn", "asset_id": asset.ID}},
	}
	first, apiErr := srv.cdnDecoratedDownstreamTarget(ctx, target, "passport-1", "profile-1", "10.0.0.1")
	if apiErr != nil {
		t.Fatalf("first assignment failed: %v", apiErr)
	}
	second, apiErr := srv.cdnDecoratedDownstreamTarget(ctx, target, "passport-2", "profile-2", "10.0.0.2")
	if apiErr != nil {
		t.Fatalf("second assignment failed: %v", apiErr)
	}
	firstURL := first["resource_packs"].([]map[string]any)[0]["url"].(string)
	secondURL := second["resource_packs"].([]map[string]any)[0]["url"].(string)
	if !strings.HasPrefix(firstURL, "https://cdn-a.example.test/") || !strings.HasPrefix(secondURL, "https://cdn-b.example.test/") {
		t.Fatalf("capacity was not reserved across assignments: %q, %q", firstURL, secondURL)
	}
	if _, apiErr := srv.cdnDecoratedDownstreamTarget(ctx, target, "passport-3", "profile-3", "10.0.0.3"); apiErr == nil || apiErr.Code != "cdn.node_unavailable" {
		t.Fatalf("third assignment should be rejected at capacity: %#v", apiErr)
	}
}

func TestCDNAssignedLoadIgnoresOldUnstartedReservation(t *testing.T) {
	now := time.Now().UTC()
	deliveries := []store.CDNDelivery{
		{ID: "recent", Status: "reserved", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute)},
		{ID: "old", Status: "reserved", CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(time.Minute)},
		{ID: "started", Status: "started", CreatedAt: now.Add(-5 * time.Minute), ExpiresAt: now.Add(time.Minute)},
		{ID: "completed", Status: "completed", CreatedAt: now, ExpiresAt: now.Add(time.Minute)},
	}
	if got := cdnAssignedLoad(deliveries, []string{"reported", "started"}, now); got != 3 {
		t.Fatalf("assigned load = %d, want 3", got)
	}
}

func TestCDNReservationIsAtomicAtCapacity(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	now := time.Now().UTC()
	var reserved atomic.Int32
	var wg sync.WaitGroup
	for index := 0; index < 24; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, ok, err := mem.ReserveCDNDelivery(ctx, store.CDNDelivery{
				ID: "delivery-" + strconv.Itoa(index), AssetID: "asset-1", NodeID: "node-1", Status: "reserved",
				CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute),
			}, 1, 0, now.Add(-cdnReservationLoadWindow))
			if err != nil {
				t.Errorf("reserve delivery: %v", err)
				return
			}
			if ok {
				reserved.Add(1)
			}
		}(index)
	}
	wg.Wait()
	if got := reserved.Load(); got != 1 {
		t.Fatalf("reserved %d deliveries at capacity 1", got)
	}
}

func TestDeleteCDNAssetCancelsOutstandingDeliveries(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemory()
	now := time.Now().UTC()
	if _, err := mem.UpsertCDNAsset(ctx, store.CDNAsset{ID: "asset-1", Name: "Pack"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.UpsertCDNDelivery(ctx, store.CDNDelivery{
		ID: "delivery-1", AssetID: "asset-1", NodeID: "node-1", Status: "started", CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, err := mem.DeleteCDNAsset(ctx, "asset-1", "asset deleted", now)
	if err != nil {
		t.Fatal(err)
	}
	if cancelled != 1 {
		t.Fatalf("cancelled deliveries = %d, want 1", cancelled)
	}
	delivery, err := mem.GetCDNDelivery(ctx, "delivery-1")
	if err != nil {
		t.Fatal(err)
	}
	if delivery.Status != "cancelled" || delivery.CompletedAt == nil || delivery.LastError != "asset deleted" {
		t.Fatalf("delivery was not cancelled: %#v", delivery)
	}
}
