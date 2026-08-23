package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoselleMC/authman/core/internal/api"
	"github.com/RoselleMC/authman/core/internal/config"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/store"
	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	ipsmodel "github.com/sjzar/ips/pkg/model"
)

func TestCopyIPGeoResponseUsesProgressRatherThanTotalDuration(t *testing.T) {
	reader := &delayedIPGeoReadCloser{remaining: 12, delay: 5 * time.Millisecond, closed: make(chan struct{})}
	var output bytes.Buffer
	written, err := copyIPGeoResponse(&output, reader, 100, 12, 20*time.Millisecond, 30*time.Millisecond, 2)
	if err != nil {
		t.Fatal(err)
	}
	if written != 12 || output.Len() != 12 {
		t.Fatalf("copied %d bytes, output=%d", written, output.Len())
	}
}

func TestGitHubReleaseAssetAPIURL(t *testing.T) {
	got := githubReleaseAssetAPIURL("sapics/ip-location-db", 463626099)
	want := "https://api.github.com/repos/sapics/ip-location-db/releases/assets/463626099"
	if got != want {
		t.Fatalf("asset API URL = %q, want %q", got, want)
	}
}

func TestCopyIPGeoResponseRejectsIdleAndTooSlowConnections(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		reader := &delayedIPGeoReadCloser{remaining: 1, delay: time.Second, closed: make(chan struct{})}
		_, err := copyIPGeoResponse(io.Discard, reader, 100, 100, 20*time.Millisecond, time.Second, 1)
		if err == nil || !strings.Contains(err.Error(), "made no progress") {
			t.Fatalf("idle error = %v", err)
		}
	})
	t.Run("too slow", func(t *testing.T) {
		reader := &delayedIPGeoReadCloser{remaining: 20, delay: 15 * time.Millisecond, closed: make(chan struct{})}
		_, err := copyIPGeoResponse(io.Discard, reader, 100, 20, 50*time.Millisecond, 40*time.Millisecond, 4)
		if err == nil || !strings.Contains(err.Error(), "too slow") {
			t.Fatalf("slow error = %v", err)
		}
	})
}

func TestDownloadIPGeoURLResumesPartialResponse(t *testing.T) {
	const body = "hello resumable database"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Disposition", `attachment; filename="test.mmdb"`)
		if r.Header.Get("Range") == "" {
			connection, buffer, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = fmt.Fprintf(buffer, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nAccept-Ranges: bytes\r\nContent-Disposition: attachment; filename=test.mmdb\r\nETag: \"test-v1\"\r\n\r\n%s", len(body), body[:5])
			_ = buffer.Flush()
			_ = connection.Close()
			return
		}
		if r.Header.Get("Range") != "bytes=5-" {
			t.Errorf("Range = %q, want bytes=5-", r.Header.Get("Range"))
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		if r.Header.Get("If-Range") != `"test-v1"` {
			t.Errorf("If-Range = %q, want an ETag validator", r.Header.Get("If-Range"))
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 5-%d/%d", len(body)-1, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)-5))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, body[5:])
	}))
	defer server.Close()

	download, err := downloadIPGeoURL(context.Background(), server.URL, nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(download.Path)
	data, err := os.ReadFile(download.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != body {
		t.Fatalf("downloaded data = %q, want %q", data, body)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

type delayedIPGeoReadCloser struct {
	remaining int
	delay     time.Duration
	closed    chan struct{}
}

func (r *delayedIPGeoReadCloser) Read(buffer []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	timer := time.NewTimer(r.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.closed:
		return 0, errors.New("reader closed")
	}
	buffer[0] = 'x'
	r.remaining--
	return 1, nil
}

func (r *delayedIPGeoReadCloser) Close() error {
	select {
	case <-r.closed:
	default:
		close(r.closed)
	}
	return nil
}

func TestCreateIPGeoSourceQueuesBackgroundDownload(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr:      ":0",
			PublicBaseURL: "http://example.test",
			AdminUsername: "admin",
			AdminPassword: "correct admin password",
			IPGeoDataDir:  t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	adminCookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodPost, "/api/admin/ip-geo/sources", `{"catalog_id":"ip66","enabled":true,"weight":1,"auto_update":true}`, adminCookie, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope api.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data := envelope.Data.(map[string]any)
	if data["status"] != string(store.IPGeoSourcePending) || data["size_bytes"] != float64(0) || data["last_updated_at"] != nil {
		t.Fatalf("unexpected queued source: %#v", data)
	}
	select {
	case sourceID := <-srv.ipGeoRefreshQ:
		job, ok := srv.beginIPGeoRefresh(sourceID)
		if !ok || job.SourceID == "" || !job.Force {
			t.Fatalf("unexpected refresh job: %#v", job)
		}
		srv.finishIPGeoRefresh(sourceID)
	default:
		t.Fatal("source creation did not queue a background refresh")
	}
}

func TestIPGeoRefreshQueueCoalescesDuplicateJobs(t *testing.T) {
	srv := New(Options{Config: config.Config{IPGeoDataDir: t.TempDir()}})
	if !srv.queueIPGeoRefresh(ipGeoRefreshJob{SourceID: "source-1"}) ||
		!srv.queueIPGeoRefresh(ipGeoRefreshJob{SourceID: "source-1", Force: true}) {
		t.Fatal("failed to queue refresh jobs")
	}
	if got := len(srv.ipGeoRefreshQ); got != 1 {
		t.Fatalf("queued jobs = %d, want 1", got)
	}
	sourceID := <-srv.ipGeoRefreshQ
	job, ok := srv.beginIPGeoRefresh(sourceID)
	if !ok || !job.Force {
		t.Fatalf("coalesced job = %#v, %t", job, ok)
	}
	if !srv.queueIPGeoRefresh(ipGeoRefreshJob{SourceID: sourceID, Force: true}) {
		t.Fatal("active refresh should satisfy duplicate manual refresh")
	}
	if got := len(srv.ipGeoRefreshQ); got != 0 {
		t.Fatalf("duplicate active jobs = %d, want 0", got)
	}
	if !srv.queueIPGeoRefresh(ipGeoRefreshJob{SourceID: sourceID, Force: true, RepeatIfActive: true}) {
		t.Fatal("failed to queue changed-source follow-up")
	}
	if got := len(srv.ipGeoRefreshQ); got != 1 {
		t.Fatalf("follow-up jobs = %d, want 1", got)
	}
	srv.finishIPGeoRefresh(sourceID)
}

func TestQueueDueIPGeoSourcesRecoversInterruptedUpdatingSource(t *testing.T) {
	srv := New(Options{Config: config.Config{IPGeoDataDir: t.TempDir()}, Store: store.NewMemory()})
	now := time.Now().UTC()
	source, err := srv.store.UpsertIPGeoSource(context.Background(), store.IPGeoSource{
		ID: "interrupted", Name: "Interrupted", Type: store.IPGeoSourceURL, Format: "mmdb",
		SourceURL: "https://example.test/database.mmdb", AutoUpdate: true,
		Status: store.IPGeoSourceUpdating, CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.queueDueIPGeoSources(context.Background())
	select {
	case sourceID := <-srv.ipGeoRefreshQ:
		if sourceID != source.ID {
			t.Fatalf("queued source = %q, want %q", sourceID, source.ID)
		}
	default:
		t.Fatal("interrupted updating source was not queued after restart")
	}
}

func TestRefreshIPGeoSourceQueuesBackgroundDownload(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr:      ":0",
			PublicBaseURL: "http://example.test",
			AdminUsername: "admin",
			AdminPassword: "correct admin password",
			IPGeoDataDir:  t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	now := time.Now().UTC()
	source, err := srv.store.UpsertIPGeoSource(context.Background(), store.IPGeoSource{
		ID: "source-1", Name: "IP66", Type: store.IPGeoSourceURL, Format: "mmdb",
		SourceURL: "https://example.test/ip66.mmdb", Status: store.IPGeoSourceReady,
		CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	adminCookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodPost, "/api/admin/ip-geo/sources/"+source.ID+"/refresh", "", adminCookie, csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refresh status = %d body=%s", rec.Code, rec.Body.String())
	}
	stored, err := srv.store.GetIPGeoSource(context.Background(), source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != store.IPGeoSourceUpdating {
		t.Fatalf("source status = %q, want updating", stored.Status)
	}
	select {
	case sourceID := <-srv.ipGeoRefreshQ:
		job, ok := srv.beginIPGeoRefresh(sourceID)
		if !ok || sourceID != source.ID || !job.Force {
			t.Fatalf("unexpected refresh job: %#v, %t", job, ok)
		}
	default:
		t.Fatal("manual refresh did not queue a background job")
	}
}

func TestIPGeoResolverDoesNotCacheExternalFailure(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		calls.Add(1)
		return ipGeoLookupResult{Provider: "ip-api.com"}
	}

	if geo := resolver.lookup(context.Background(), "8.8.8.8"); geo != nil {
		t.Fatalf("unexpected geo: %#v", geo)
	}
	if geo := resolver.lookup(context.Background(), "8.8.8.8"); geo != nil {
		t.Fatalf("unexpected geo: %#v", geo)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("failed lookup calls = %d, want 2", got)
	}
}

func TestIPGeoLookupAcceptsSyntacticallyValidNonPublicAddress(t *testing.T) {
	ip, valid := normalizeIPGeoLookupIP("192.0.2.44")
	if !valid || ip != "192.0.2.44" {
		t.Fatalf("normalizeIPGeoLookupIP() = %q, %t, want a valid non-public address", ip, valid)
	}

	resolver := newIPGeoResolver()
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		t.Fatal("non-public addresses must not call the external fallback")
		return ipGeoLookupResult{}
	}
	result := resolver.lookupDetailed(context.Background(), ip)
	if result.Provider != "local_network" || result.Geo == nil || result.Geo.CountryCode != "UN" {
		t.Fatalf("unexpected non-public lookup result: %#v", result)
	}
}

func TestIPGeoResolverFallsBackWhenEveryLocalDatabaseMisses(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.replaceReaders([]ipGeoDatabaseReader{{
		source: store.IPGeoSource{ID: "empty", Name: "Empty", DataFamily: "empty", Weight: 1},
		reader: fakeIPGeoReader("", ""),
	}})
	var calls atomic.Int32
	resolver.external = func(_ context.Context, ip string) ipGeoLookupResult {
		calls.Add(1)
		geo := testGeo(ip, "US", "United States")
		return ipGeoLookupResult{
			Geo:      geo,
			Provider: "ip-api.com",
			Evidence: []ipGeoLookupEvidence{{SourceID: "external:ip-api.com", Status: "fallback", Geo: cloneGeo(geo)}},
		}
	}

	result := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	if result.Provider != "ip-api.com" || result.Geo == nil || result.Geo.CountryCode != "US" {
		t.Fatalf("unexpected fallback result: %#v", result)
	}
	if calls.Load() != 1 {
		t.Fatalf("external fallback calls = %d, want 1", calls.Load())
	}
	if len(result.Evidence) != 2 || result.Evidence[0].Status != "no_match" || result.Evidence[1].Status != "fallback" {
		t.Fatalf("unexpected fallback evidence: %#v", result.Evidence)
	}
}

func TestIPGeoResolverCachesSuccessfulExternalLookup(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		calls.Add(1)
		return ipGeoLookupResult{Provider: "ip-api.com", Geo: testGeo("8.8.8.8", "US", "United States")}
	}

	first := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	second := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	if first.Geo == nil || second.Geo == nil || !second.Cached {
		t.Fatalf("expected cached successful result, first=%#v second=%#v", first, second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("successful lookup calls = %d, want 1", got)
	}
}

func TestIPGeoResolverRefreshBypassesCacheAndReplacesOnlyOnSuccess(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		switch calls.Add(1) {
		case 1:
			return ipGeoLookupResult{Provider: "ip-api.com", Geo: testGeo("8.8.8.8", "US", "United States")}
		case 2:
			return ipGeoLookupResult{Provider: "ip-api.com"}
		default:
			return ipGeoLookupResult{Provider: "ip-api.com", Geo: testGeo("8.8.8.8", "CA", "Canada")}
		}
	}

	initial := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	failed := resolver.refreshDetailed(context.Background(), "8.8.8.8")
	retained := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	replaced := resolver.refreshDetailed(context.Background(), "8.8.8.8")
	current := resolver.lookupDetailed(context.Background(), "8.8.8.8")

	if initial.Geo == nil || initial.Geo.CountryCode != "US" {
		t.Fatalf("unexpected initial result: %#v", initial)
	}
	if failed.Geo != nil {
		t.Fatalf("failed refresh unexpectedly returned geo: %#v", failed)
	}
	if retained.Geo == nil || retained.Geo.CountryCode != "US" || !retained.Cached {
		t.Fatalf("failed refresh replaced cached result: %#v", retained)
	}
	if replaced.Geo == nil || replaced.Geo.CountryCode != "CA" {
		t.Fatalf("successful refresh did not return replacement: %#v", replaced)
	}
	if current.Geo == nil || current.Geo.CountryCode != "CA" || !current.Cached {
		t.Fatalf("successful refresh was not cached: %#v", current)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("external calls = %d, want 3", got)
	}
}

func TestIPGeoResolverLocalOnlyDoesNotCallExternalFallback(t *testing.T) {
	resolver := newIPGeoResolver()
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		calls.Add(1)
		return ipGeoLookupResult{Geo: testGeo("8.8.8.8", "US", "United States")}
	}
	if geo := resolver.lookupLocalOnly("8.8.8.8"); geo != nil {
		t.Fatalf("unexpected geo without a local database: %#v", geo)
	}
	if calls.Load() != 0 {
		t.Fatal("critical-path local lookup called the external fallback")
	}
}

func TestIPGeoResolverBatchCachesSuccessAndRetriesFailure(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	var calls atomic.Int32
	requests := make([][]string, 0, 2)
	resolver.externalBatch = func(_ context.Context, ips []string) map[string]ipGeoLookupResult {
		calls.Add(1)
		requests = append(requests, append([]string(nil), ips...))
		return map[string]ipGeoLookupResult{
			"8.8.8.8": {Provider: "ip-api.com", Geo: testGeo("8.8.8.8", "US", "United States")},
		}
	}

	first := resolver.lookupBatch(context.Background(), []string{"8.8.8.8", "1.1.1.1", "8.8.8.8"})
	second := resolver.lookupBatch(context.Background(), []string{"8.8.8.8", "1.1.1.1"})
	if first["8.8.8.8"] == nil || second["8.8.8.8"] == nil {
		t.Fatal("successful batch result was not returned and cached")
	}
	if first["1.1.1.1"] != nil || second["1.1.1.1"] != nil {
		t.Fatal("failed batch result unexpectedly resolved")
	}
	if calls.Load() != 2 {
		t.Fatalf("batch calls = %d, want 2", calls.Load())
	}
	if len(requests) != 2 || len(requests[0]) != 2 || len(requests[1]) != 1 || requests[1][0] != "1.1.1.1" {
		t.Fatalf("unexpected batch requests: %#v", requests)
	}
}

func TestPublicIPRejectsDocumentationAndSharedRanges(t *testing.T) {
	for _, ip := range []string{"192.0.2.1", "198.51.100.10", "203.0.113.77", "100.64.0.1", "2001:db8::1"} {
		if publicIP(ip) {
			t.Fatalf("publicIP(%q) = true, want false", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !publicIP(ip) {
			t.Fatalf("publicIP(%q) = false, want true", ip)
		}
	}
}

func TestIPGeoFormatInferenceAndArchiveSelection(t *testing.T) {
	if got := ipGeoFormatForFilename("CITY.MMDB"); got != "mmdb" {
		t.Fatalf("uppercase MMDB format = %q, want mmdb", got)
	}
	if archiveIPGeoEntryMatches("README.md", "mmdb") {
		t.Fatal("README was selected as an MMDB archive entry")
	}
	if archiveIPGeoEntryMatches("qqwry.dat", "mmdb") {
		t.Fatal("a mismatched database format was selected from the archive")
	}
	if !archiveIPGeoEntryMatches("nested/Country.MMDB", "mmdb") {
		t.Fatal("uppercase MMDB archive entry was not selected")
	}
}

func TestIPGeoSettingsKeepFallbackProviderAccurate(t *testing.T) {
	settings := normalizeIPGeoSettings(ipGeoSettingsRequest{Provider: "legacy-provider"})
	if settings.Provider != "ip-api.com" {
		t.Fatalf("provider = %q, want ip-api.com", settings.Provider)
	}
}

func TestIPGeoSourceDataUsesEmptyFieldArray(t *testing.T) {
	data := ipGeoSourceData(store.IPGeoSource{})
	fields, ok := data["fields"].([]string)
	if !ok || fields == nil || len(fields) != 0 {
		t.Fatalf("fields = %#v, want a non-nil empty array", data["fields"])
	}
}

func TestIPGeoRetryScheduleIsSoonerThanNormalUpdate(t *testing.T) {
	now := time.Now().UTC()
	source := store.IPGeoSource{Type: store.IPGeoSourceURL, AutoUpdate: true, UpdateIntervalHours: 24}
	initial := nextIPGeoRetry(source, now)
	if initial == nil || !initial.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("initial retry = %v, want five minutes", initial)
	}
	source.StorageFilename = "current.mmdb"
	ready := nextIPGeoRetry(source, now)
	if ready == nil || !ready.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("ready-source retry = %v, want thirty minutes", ready)
	}
}

func TestIPGeoResolverUsesLocalDatabaseBeforeExternalFallback(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{{
		source: store.IPGeoSource{ID: "local", Name: "Local", DataFamily: "local", Weight: 1},
		reader: fakeIPGeoReader("US", "United States"),
	}})
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		calls.Add(1)
		return ipGeoLookupResult{Geo: testGeo("8.8.8.8", "ZZ", "Fallback")}
	}

	result := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	if result.Provider != "local_database" || result.Geo == nil || result.Geo.CountryCode != "US" {
		t.Fatalf("unexpected local result: %#v", result)
	}
	if calls.Load() != 0 {
		t.Fatalf("external fallback was called despite a local result")
	}
}

func TestIPGeoResolverMergesLocalASNWithFallbackLocation(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{{
		source: store.IPGeoSource{ID: "asn", Name: "ASN", DataFamily: "asn", Weight: 1},
		reader: fakeMMDBIPGeoReader(map[string]string{
			"autonomous_system_number":       "13335",
			"autonomous_system_organization": "Cloudflare, Inc.",
		}),
	}})
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		calls.Add(1)
		return ipGeoLookupResult{Provider: "ip-api.com", Geo: testGeo("1.1.1.1", "US", "United States")}
	}

	first := resolver.lookupDetailed(context.Background(), "1.1.1.1")
	second := resolver.lookupDetailed(context.Background(), "1.1.1.1")
	if first.Geo == nil || first.Geo.CountryCode != "US" || first.Geo.ASN != "AS13335" || first.Geo.ISP != "Cloudflare, Inc." {
		t.Fatalf("local network identity was not merged into fallback location: %#v", first)
	}
	if second.Geo == nil || !second.Cached || second.Geo.ASN != "AS13335" {
		t.Fatalf("merged result was not cached: %#v", second)
	}
	if calls.Load() != 1 {
		t.Fatalf("external fallback calls = %d, want 1", calls.Load())
	}
}

func TestIPGeoResolverRetriesFallbackAfterASNOnlyResult(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{{
		source: store.IPGeoSource{ID: "asn", Name: "ASN", DataFamily: "asn", Weight: 1},
		reader: fakeMMDBIPGeoReader(map[string]string{
			"autonomous_system_number":       "15169",
			"autonomous_system_organization": "Google LLC",
		}),
	}})
	var calls atomic.Int32
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		if calls.Add(1) == 1 {
			return ipGeoLookupResult{Provider: "ip-api.com"}
		}
		return ipGeoLookupResult{Provider: "ip-api.com", Geo: testGeo("8.8.8.8", "US", "United States")}
	}

	partial := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	resolved := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	if partial.Geo == nil || partial.Geo.ASN != "AS15169" || ipGeoHasLocation(partial.Geo) {
		t.Fatalf("unexpected first ASN-only result: %#v", partial)
	}
	if resolved.Geo == nil || resolved.Geo.CountryCode != "US" || resolved.Geo.ASN != "AS15169" {
		t.Fatalf("fallback was not retried and merged: %#v", resolved)
	}
	if calls.Load() != 2 {
		t.Fatalf("external fallback calls = %d, want 2", calls.Load())
	}
}

func TestAdminIPGeoRefreshRejectsASNOnlyPartialResult(t *testing.T) {
	srv := New(Options{
		Config: config.Config{HTTPAddr: ":0", PublicBaseURL: "http://example.test", AdminUsername: "admin", AdminPassword: "correct admin password", IPGeoDataDir: t.TempDir()},
		Logger: slog.Default(), Store: store.NewMemory(),
	})
	srv.ipGeo.replaceReaders([]ipGeoDatabaseReader{{
		source: store.IPGeoSource{ID: "asn", Name: "ASN", DataFamily: "asn", Weight: 1},
		reader: fakeMMDBIPGeoReader(map[string]string{
			"autonomous_system_number":       "13335",
			"autonomous_system_organization": "Cloudflare, Inc.",
		}),
	}})
	srv.ipGeo.external = func(context.Context, string) ipGeoLookupResult {
		return ipGeoLookupResult{Provider: "ip-api.com"}
	}
	cookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodPost, "/api/admin/ip-geo/lookup", `{"ip":"1.1.1.1","refresh":true}`, cookie, csrf)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "ip_geo.refresh_failed") {
		t.Fatalf("refresh status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestIPGeoResolverCollapsesMirrorsInSameDataFamily(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{
		{source: store.IPGeoSource{ID: "mirror-a", Name: "Mirror A", DataFamily: "same-upstream", Weight: 5}, reader: fakeIPGeoReader("AA", "Alpha")},
		{source: store.IPGeoSource{ID: "mirror-b", Name: "Mirror B", DataFamily: "same-upstream", Weight: 5}, reader: fakeIPGeoReader("AA", "Alpha")},
		{source: store.IPGeoSource{ID: "independent", Name: "Independent", DataFamily: "independent", Weight: 7}, reader: fakeIPGeoReader("BB", "Beta")},
	})
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		t.Fatal("external fallback should not be called")
		return ipGeoLookupResult{}
	}

	result := resolver.lookupDetailed(context.Background(), "8.8.8.8")
	if result.Geo == nil || result.Geo.CountryCode != "BB" {
		t.Fatalf("same-family mirrors inflated the vote: %#v", result.Geo)
	}
}

func TestIPGeoResolverFillsMissingCityFromAnotherLocalizedSource(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{
		{
			source: store.IPGeoSource{ID: "regional", Name: "Regional", DataFamily: "regional", Weight: 5},
			reader: fakeMMDBIPGeoReader(map[string]string{
				"country":      `{"iso_code":"CN","names":{"en":"China","zh-CN":"中国"}}`,
				"subdivisions": `[{"iso_code":"ZJ","names":{"en":"Zhejiang","zh-CN":"浙江"}}]`,
			}),
		},
		{
			source: store.IPGeoSource{ID: "city", Name: "City", DataFamily: "city", Weight: 1},
			reader: fakeMMDBIPGeoReader(map[string]string{
				"country": `{"iso_code":"CN","names":{"en":"China","zh-CN":"中国"}}`,
				"city":    `{"names":{"en":"Hangzhou","zh-CN":"杭州"}}`,
			}),
		},
	})
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		t.Fatal("external fallback should not be called when local sources can combine a location")
		return ipGeoLookupResult{}
	}

	result := resolver.lookupDetailed(context.Background(), "223.5.5.5")
	if result.Geo == nil {
		t.Fatal("combined local result is nil")
	}
	if got := result.Geo.Locales["en"]; got.Country != "China" || got.Region != "Zhejiang" || got.City != "Hangzhou" {
		t.Fatalf("unexpected English location: %#v", got)
	}
	if got := result.Geo.Locales["zh"]; got.Country != "中国" || got.Region != "浙江" || got.City != "杭州" {
		t.Fatalf("unexpected Chinese location: %#v", got)
	}
}

func TestIPGeoResolverKeepsCoordinatesWithMostSpecificWinningLocation(t *testing.T) {
	resolver := newIPGeoResolver()
	resolver.configure(time.Hour, time.Second)
	resolver.replaceReaders([]ipGeoDatabaseReader{
		{
			source: store.IPGeoSource{ID: "country", Name: "Country coordinates", DataFamily: "country", Weight: 2},
			reader: fakeMMDBIPGeoReader(map[string]string{
				"country":   `{"iso_code":"CN","names":{"en":"China","zh-CN":"中国"}}`,
				"latitude":  "34.7732",
				"longitude": "113.722",
			}),
		},
		{
			source: store.IPGeoSource{ID: "city", Name: "City coordinates", DataFamily: "city", Weight: 1},
			reader: fakeMMDBIPGeoReader(map[string]string{
				"country_code": "CN",
				"city":         `{"names":{"en":"Taizhou (Haimen)","zh-CN":"台州（海门）"}}`,
				"latitude":     "28.6528",
				"longitude":    "121.427",
			}),
		},
	})
	resolver.external = func(context.Context, string) ipGeoLookupResult {
		t.Fatal("external fallback should not be called")
		return ipGeoLookupResult{}
	}

	result := resolver.lookupDetailed(context.Background(), "125.126.42.252")
	if result.Geo == nil || result.Geo.Latitude == nil || result.Geo.Longitude == nil {
		t.Fatalf("combined local result has no coordinates: %#v", result.Geo)
	}
	if got := result.Geo.Locales["en"].City; got != "Taizhou (Haimen)" {
		t.Fatalf("city = %q, want Taizhou (Haimen)", got)
	}
	if *result.Geo.Latitude != 28.6528 || *result.Geo.Longitude != 121.427 {
		t.Fatalf("coordinates = %f,%f, want 28.6528,121.427", *result.Geo.Latitude, *result.Geo.Longitude)
	}
}

func TestIPGeoPlainReaderUsesSJZARGeoNamesTranslations(t *testing.T) {
	tests := []struct {
		name    string
		country string
		region  string
		city    string
	}{
		{name: "English database", country: "China", region: "Zhejiang", city: "Hangzhou"},
		{name: "Chinese database", country: "中国", region: "浙江", city: "杭州"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate := candidateFromIPInfo("plain", &ipsmodel.IPInfo{Data: map[string]string{
				ipsmodel.Country:  test.country,
				ipsmodel.Province: test.region,
				ipsmodel.City:     test.city,
			}})
			if candidate.countryCode != "CN" {
				t.Fatalf("country code = %q, want CN", candidate.countryCode)
			}
			if candidate.countryEN != "China" || candidate.regionEN != "Zhejiang" || candidate.cityEN != "Hangzhou" {
				t.Fatalf("unexpected English translation: %#v", candidate)
			}
			if candidate.countryZH != "中国" || candidate.regionZH != "浙江" || candidate.cityZH != "杭州" {
				t.Fatalf("unexpected Chinese translation: %#v", candidate)
			}
		})
	}
}

func TestIPGeoFlatMMDBFieldsUseSJZARGeoNamesTranslations(t *testing.T) {
	candidate := candidateFromIPInfo("mmdb", &ipsmodel.IPInfo{Data: map[string]string{
		"country_name": `"China"`,
		"region_name":  `"Zhejiang"`,
		"city_name":    `"Hangzhou"`,
	}})
	if candidate.countryCode != "CN" {
		t.Fatalf("country code = %q, want CN", candidate.countryCode)
	}
	if candidate.countryEN != "China" || candidate.regionEN != "Zhejiang" || candidate.cityEN != "Hangzhou" {
		t.Fatalf("unexpected English translation: %#v", candidate)
	}
	if candidate.countryZH != "中国" || candidate.regionZH != "浙江" || candidate.cityZH != "杭州" {
		t.Fatalf("unexpected Chinese translation: %#v", candidate)
	}
}

func TestIPGeoMMDBReaderPreservesLocalizedFieldsAndTraits(t *testing.T) {
	dataDir := t.TempDir()
	filename := filepath.Join(dataDir, ".upload-without-extension")
	tree, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType: "GeoIP2-City",
		IPVersion:    6,
		Languages:    []string{"en", "zh-CN"},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := mmdbtype.Map{
		"country": mmdbtype.Map{
			"geoname_id": mmdbtype.Uint32(6252001),
			"iso_code":   mmdbtype.String("US"),
			"names": mmdbtype.Map{
				"en": mmdbtype.String("United States"),
			},
		},
		"subdivisions": mmdbtype.Slice{mmdbtype.Map{
			"geoname_id": mmdbtype.Uint32(5332921),
			"iso_code":   mmdbtype.String("CA"),
			"names": mmdbtype.Map{
				"en": mmdbtype.String("California"),
			},
		}},
		"city": mmdbtype.Map{
			"geoname_id": mmdbtype.Uint32(5375480),
			"names": mmdbtype.Map{
				"en": mmdbtype.String("Mountain View"),
			},
		},
		"traits": mmdbtype.Map{
			"autonomous_system_number":       mmdbtype.Uint32(15169),
			"autonomous_system_organization": mmdbtype.String("Google LLC"),
			"isp":                            mmdbtype.String("Google LLC"),
		},
	}
	_, network, err := net.ParseCIDR("8.8.8.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if err = tree.Insert(network, record); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tree.WriteTo(file); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}

	server := &Server{cfg: config.Config{IPGeoDataDir: dataDir}}
	installed, err := server.installIPGeoDatabase(store.IPGeoSource{ID: "uploaded"}, filename, "SMOKE.MMDB", "upload")
	if err != nil {
		t.Fatal(err)
	}
	if installed.Format != "mmdb" {
		t.Fatalf("inferred format = %q, want mmdb", installed.Format)
	}
	database, err := openIPGeoDatabaseReader(installed, filepath.Join(dataDir, installed.StorageFilename))
	if err != nil {
		t.Fatal(err)
	}
	defer database.reader.Close()
	info, err := safeIPGeoFind(database.reader, net.ParseIP("8.8.8.8"))
	if err != nil {
		t.Fatal(err)
	}
	candidate := candidateFromIPInfo(database.reader.Meta().Format, info)
	if candidate.countryCode != "US" || candidate.countryEN != "United States" || candidate.countryZH != "美国" {
		t.Fatalf("unexpected country fields: %#v", candidate)
	}
	if candidate.regionEN != "California" || candidate.regionZH != "加州" || candidate.cityZH != "芒廷维尤" {
		t.Fatalf("unexpected localized location fields: %#v", candidate)
	}
	if candidate.asn != "AS15169" || candidate.isp != "Google LLC" {
		t.Fatalf("unexpected network fields: %#v", candidate)
	}
	missing, err := safeIPGeoFind(database.reader, net.ParseIP("9.9.9.9"))
	if err == nil && !candidateFromIPInfo(database.reader.Meta().Format, missing).empty() {
		t.Fatalf("unexpected candidate for an address outside the database: %#v", missing)
	}
}

type staticIPGeoReader struct {
	meta *ipsmodel.Meta
	info *ipsmodel.IPInfo
}

func fakeIPGeoReader(code string, country string) *staticIPGeoReader {
	return &staticIPGeoReader{
		meta: &ipsmodel.Meta{Format: "plain", IPVersion: ipsmodel.IPv4 | ipsmodel.IPv6, Fields: []string{"country", "country_code"}},
		info: &ipsmodel.IPInfo{Data: map[string]string{"country": country, "country_code": code}, Fields: []string{"country", "country_code"}},
	}
}

func fakeMMDBIPGeoReader(data map[string]string) *staticIPGeoReader {
	fields := make([]string, 0, len(data))
	for key := range data {
		fields = append(fields, key)
	}
	sort.Strings(fields)
	return &staticIPGeoReader{
		meta: &ipsmodel.Meta{Format: "mmdb", IPVersion: ipsmodel.IPv4 | ipsmodel.IPv6, Fields: fields},
		info: &ipsmodel.IPInfo{Data: data, Fields: fields},
	}
}

func (reader *staticIPGeoReader) Meta() *ipsmodel.Meta { return reader.meta }

func (reader *staticIPGeoReader) Find(ip net.IP) (*ipsmodel.IPInfo, error) {
	copy := *reader.info
	copy.IP = append(net.IP(nil), ip...)
	copy.Data = map[string]string{}
	for key, value := range reader.info.Data {
		copy.Data[key] = value
	}
	return &copy, nil
}

func (reader *staticIPGeoReader) SetOption(any) error { return nil }
func (reader *staticIPGeoReader) Close() error        { return nil }

func testGeo(ip string, code string, country string) *identity.IPGeo {
	return &identity.IPGeo{
		IP:          ip,
		CountryCode: code,
		Locales: map[string]identity.IPGeoLocale{
			"en": {Country: country},
		},
	}
}
