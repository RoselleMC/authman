package server

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RoselleMC/authman/core/internal/api"
	"github.com/RoselleMC/authman/core/internal/audit"
	"github.com/RoselleMC/authman/core/internal/config"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/node"
	"github.com/RoselleMC/authman/core/internal/store"
	"github.com/RoselleMC/authman/internal/publicip"
)

func geoAt(ip string, code string, lat float64, lon float64) *identity.IPGeo {
	latitude := lat
	longitude := lon
	return &identity.IPGeo{
		IP:          ip,
		CountryCode: code,
		Latitude:    &latitude,
		Longitude:   &longitude,
		Locales:     map[string]identity.IPGeoLocale{"en": {Country: code}},
	}
}

func TestGeoCoordinateFallsBackToCountryWithoutOverridingGeoIPCoordinates(t *testing.T) {
	lat, lon, precision, ok := geoCoordinate(&identity.IPGeo{CountryCode: "us"})
	if !ok || precision != "country" || lat == 0 || lon == 0 {
		t.Fatalf("country fallback = (%v, %v, %q, %t)", lat, lon, precision, ok)
	}

	exact := geoAt("8.8.8.8", "US", 37.75, -97.82)
	lat, lon, precision, ok = geoCoordinate(exact)
	if !ok || precision != "" || lat != 37.75 || lon != -97.82 {
		t.Fatalf("exact coordinate = (%v, %v, %q, %t)", lat, lon, precision, ok)
	}

	if _, _, _, ok = geoCoordinate(&identity.IPGeo{CountryCode: "UN"}); ok {
		t.Fatal("local or unknown country unexpectedly resolved")
	}
}

func TestRecordNodeObservedIPIsEphemeralAndAdditive(t *testing.T) {
	srv := New(Options{Config: config.Config{IPGeoDataDir: t.TempDir()}, Store: store.NewMemory()})
	now := time.Now().UTC()
	if _, ok := srv.nodeObservedIP("node-1"); ok {
		t.Fatal("unexpected observation before any heartbeat")
	}
	srv.recordNodeObservedIP("node-1", "8.8.8.8", now)
	if ip, ok := srv.nodeObservedIP("node-1"); !ok || ip != "8.8.8.8" {
		t.Fatalf("observed ip = %q, %t, want 8.8.8.8", ip, ok)
	}
	// Empty IPs (e.g. an unresolved remote addr) must never overwrite a real one.
	srv.recordNodeObservedIP("node-1", "", now.Add(time.Minute))
	if ip, _ := srv.nodeObservedIP("node-1"); ip != "8.8.8.8" {
		t.Fatalf("empty ip overwrote observation: %q", ip)
	}
}

func TestEffectiveNodeIPPrefersInstanceWANAndFallsBackToCoreForPrivateObservation(t *testing.T) {
	srv := New(Options{
		Config: config.Config{PublicBaseURL: "http://10.0.0.1", IPGeoDataDir: t.TempDir()},
		Store:  store.NewMemory(),
	})
	srv.overviewEgressIP = func(context.Context) string { return "4.4.4.4" }
	now := time.Now().UTC()

	srv.recordNodeNetworkObservation("node-1", "172.19.0.1", nil, now)
	if ip, source := srv.effectiveNodeIP(context.Background(), "node-1"); ip != "4.4.4.4" || source != "core" {
		t.Fatalf("private observation fallback = %q %q, want Core WAN", ip, source)
	}

	srv.recordNodeNetworkObservation("node-1", "172.19.0.1", &publicip.Report{
		LastError: "all public IP sources failed",
	}, now)
	observation, _ := srv.nodeNetworkObservation("node-1")
	if !observation.Network.CheckedAt.IsZero() {
		t.Fatalf("failed WAN discovery recorded a successful check time: %s", observation.Network.CheckedAt)
	}

	srv.recordNodeNetworkObservation("node-1", "172.19.0.1", &publicip.Report{
		WANIP: "8.8.8.8", CheckedAt: now, SourceCount: 3, ConsensusCount: 2,
	}, now)
	if ip, source := srv.effectiveNodeIP(context.Background(), "node-1"); ip != "8.8.8.8" || source != "instance" {
		t.Fatalf("instance WAN selection = %q %q", ip, source)
	}

	srv.recordNodeNetworkObservation("node-1", "1.1.1.1", &publicip.Report{
		WANIP: "8.8.8.8", CheckedAt: now, SourceCount: 3, ConsensusCount: 2,
	}, now)
	if ip, source := srv.effectiveNodeIP(context.Background(), "node-1"); ip != "1.1.1.1" || source != "observed" {
		t.Fatalf("public observation selection = %q %q", ip, source)
	}
}

func TestAdminOverviewMapAssemblesRealEntitiesAndFlows(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr: ":0", PublicBaseURL: "http://10.0.0.1",
			AdminUsername: "admin", AdminPassword: "correct admin password",
			IPGeoDataDir: t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	srv.overviewEgressIP = func(context.Context) string { return "4.4.4.4" }
	srv.ipGeo.configure(time.Hour, time.Second)
	srv.ipGeo.externalBatch = func(_ context.Context, ips []string) map[string]ipGeoLookupResult {
		out := make(map[string]ipGeoLookupResult, len(ips))
		coords := map[string]*identity.IPGeo{
			"8.8.8.8": geoAt("8.8.8.8", "US", 37.75, -97.82),
			"8.8.4.4": geoAt("8.8.4.4", "SG", 1.35, 103.82),
			"1.1.1.1": geoAt("1.1.1.1", "AU", -33.86, 151.20),
			"9.9.9.9": geoAt("9.9.9.9", "JP", 35.68, 139.69),
			"4.4.4.4": geoAt("4.4.4.4", "DE", 50.11, 8.68),
			// Country-only MMDBs are common in production. The map must still
			// place this audit event without claiming city-level precision.
			"208.67.222.222": {
				IP:          "208.67.222.222",
				CountryCode: "GB",
				Locales:     map[string]identity.IPGeoLocale{"en": {Country: "United Kingdom"}},
			},
		}
		for _, ip := range ips {
			if geo, ok := coords[ip]; ok {
				out[ip] = ipGeoLookupResult{Provider: "ip-api.com", Geo: geo}
			}
		}
		return out
	}

	ctx := context.Background()
	now := time.Now().UTC()

	portal, portalToken, err := srv.nodes.CreateKindForServer(ctx, "Portal A", "limbo_portal", "", now)
	if err != nil {
		t.Fatal(err)
	}
	down, downToken, err := srv.nodes.CreateKindForServer(ctx, "Survival", "downstream_velocity", "default", now)
	if err != nil {
		t.Fatal(err)
	}
	cdn, cdnToken, err := srv.nodes.CreateKindForServer(ctx, "Edge Sydney", "cdn", "", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{portalToken, downToken, cdnToken} {
		if _, err := srv.nodes.Heartbeat(ctx, token, node.HeartbeatMetadata{}, now); err != nil {
			t.Fatal(err)
		}
	}
	portal, err = srv.nodes.Update(ctx, portal.ID, portal.Name, map[string]any{
		"location_mode": "manual", "location_country_code": "US",
		"location_latitude": 37.75, "location_longitude": -97.82,
	})
	if err != nil {
		t.Fatal(err)
	}
	down, err = srv.nodes.Update(ctx, down.ID, down.Name, map[string]any{
		"location_mode": "manual", "location_country_code": "AU",
		"location_latitude": -33.86, "location_longitude": 151.20,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Heartbeats often arrive over a private service network. Manual deployment
	// locations must still make both endpoints and their flows visible.
	srv.recordNodeObservedIP(portal.ID, "10.130.40.10", now)
	srv.recordNodeObservedIP(down.ID, "10.130.40.20", now)
	manifestRevision, err := srv.currentCDNManifestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.UpsertCDNNodeStatus(ctx, store.CDNNodeStatus{
		NodeID: cdn.ID, ObservedIP: "8.8.4.4", ManifestRevision: manifestRevision,
		Reachable: true, ActiveTransfers: 3, EgressBytesPerSecond: 2048, ReportedAt: now, LastSyncAt: &now, LastProbeAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.UpsertPresence(ctx, store.PlayerPresence{
		ID: "p1", PassportID: "pass-1", ProfileID: "prof-1", ServerID: "default", NodeID: down.ID,
		ProtocolName: "Steve", RemoteAddr: "9.9.9.9:51000", ConnectedAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.store.UpsertDownstreamServer(ctx, store.DownstreamServer{
		ID: "fallback", Slug: "fallback", DisplayName: "Fallback server", Status: "active",
		PortalConfig: map[string]any{
			"location_mode": "manual", "location_country_code": "DE",
			"location_latitude": 50.11, "location_longitude": 8.68,
		},
	}); err != nil {
		t.Fatal(err)
	}
	srv.store.AppendAuditEvent(ctx, audit.NewEvent(now, audit.ActorNode, portal.ID, audit.TargetPlayer, "pass-1", "player.resolve", map[string]any{"remote_ip": "9.9.9.9", "kind": "limbo_portal"}))
	srv.store.AppendAuditEvent(ctx, audit.NewEvent(now, audit.ActorNode, down.ID, audit.TargetPlayer, "pass-1", "player.resolve", map[string]any{"remote_ip": "9.9.9.9", "kind": "downstream_velocity"}))
	sessionResolve := audit.NewEvent(now, audit.ActorNode, portal.ID, audit.TargetDownstreamServer, "default", "portal.target.resolve", map[string]any{
		"remote_ip": "9.9.9.9", "server_id": "default", "protocol_version": 774,
	})
	metadataResolve := audit.NewEvent(now, audit.ActorNode, portal.ID, audit.TargetDownstreamServer, "fallback", "portal.target.resolve", map[string]any{
		"remote_ip": "9.9.9.9", "server_id": "fallback", "protocol_version": 0,
	})
	if sessionResolve, err = srv.store.AppendAuditEvent(ctx, sessionResolve); err != nil {
		t.Fatal(err)
	}
	if metadataResolve, err = srv.store.AppendAuditEvent(ctx, metadataResolve); err != nil {
		t.Fatal(err)
	}
	srv.store.AppendAuditEvent(ctx, audit.NewEvent(now, audit.ActorAdmin, "admin-1", audit.TargetSystem, "smtp", "admin.smtp.update", map[string]any{"client_ip": "208.67.222.222"}))
	srv.store.AppendAuditEvent(ctx, audit.NewEvent(now, audit.ActorSystem, "scheduler", audit.TargetSystem, "maintenance", "system.maintenance", map[string]any{
		"metadata": map[string]any{"origin_ip": "10.20.30.40"},
	}))
	expiredLogin := audit.NewEvent(now.Add(-overviewMapActivityWindow-time.Second), audit.ActorNode, portal.ID, audit.TargetPlayer, "expired-passport", "player.resolve", map[string]any{
		"remote_ip": "9.9.9.9", "kind": "limbo_portal",
	})
	if expiredLogin, err = srv.store.AppendAuditEvent(ctx, expiredLogin); err != nil {
		t.Fatal(err)
	}

	cookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodGet, "/api/admin/overview/map", "", cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("map status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope api.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data, ok := envelope.Data.(map[string]any)
	if !ok {
		t.Fatalf("unexpected payload: %#v", envelope.Data)
	}

	entities, _ := data["entities"].([]any)
	byType := map[string]int{}
	activityExpires := map[string]string{}
	fallbackEvents := map[string]bool{}
	coreFound := false
	playerActivityMarkers := 0
	for _, raw := range entities {
		entity, _ := raw.(map[string]any)
		entityType := stringField(entity, "type")
		byType[entityType]++
		if entityType == "core" {
			coreFound = true
			if numberField(entity, "lat") != 50.11 || numberField(entity, "lon") != 8.68 {
				t.Fatalf("core entity does not use discovered egress location: %#v", entity)
			}
		}
		if id := stringField(entity, "id"); strings.HasPrefix(id, "activity-") {
			activityExpires[id] = stringField(entity, "expires_at")
			if stringField(entity, "ip") == "9.9.9.9" {
				playerActivityMarkers++
			}
		}
		if _, hasLat := entity["lat"].(float64); !hasLat {
			t.Fatalf("entity without coordinate placed on map: %#v", entity)
		}
		switch stringField(entity, "event_type") {
		case "admin.smtp.update":
			if stringField(entity, "status") != "recent" || stringField(entity, "event_type") != "admin.smtp.update" || stringField(entity, "expires_at") == "" {
				t.Fatalf("unexpected transient audit entity: %#v", entity)
			}
			if stringField(entity, "outcome") != "success" {
				t.Fatalf("transient audit entity outcome = %#v", entity["outcome"])
			}
			if stringField(entity, "coordinate_precision") != "country" {
				t.Fatalf("country-only audit entity precision = %#v", entity["coordinate_precision"])
			}
		case "admin.session.login":
			fallbackEvents[stringField(entity, "event_type")] = true
			if stringField(entity, "coordinate_precision") != "core" ||
				numberField(entity, "lat") != 50.11 || numberField(entity, "lon") != 8.68 {
				t.Fatalf("unlocated activity did not fall back to core: %#v", entity)
			}
		}
	}
	if !coreFound {
		t.Fatal("discovered Core instance was not placed on the map")
	}
	if playerActivityMarkers != 0 {
		t.Fatalf("audit events for an active presence created %d duplicate player markers", playerActivityMarkers)
	}
	for _, eventType := range []string{"admin.session.login"} {
		if !fallbackEvents[eventType] {
			t.Fatalf("missing Core-fallback activity %q", eventType)
		}
	}
	for _, want := range []string{"core", "portal", "downstream", "cdn", "player", "other"} {
		if byType[want] == 0 {
			t.Fatalf("missing %q entity; entities=%v", want, byType)
		}
	}

	flows, _ := data["flows"].([]any)
	phases := map[string]int{}
	persistentConnections := 0
	metadataFlowFound := false
	playerPulseFound := false
	corePulseFound := false
	for _, raw := range flows {
		flow, _ := raw.(map[string]any)
		phases[stringField(flow, "phase")]++
		flowID := stringField(flow, "id")
		if stringField(flow, "from_entity_id") == "" || stringField(flow, "to_entity_id") == "" {
			t.Fatalf("flow is missing endpoint entity identity: %#v", flow)
		}
		persistent, _ := flow["persistent"].(bool)
		if persistent {
			persistentConnections++
			if stringField(flow, "phase") != "connection" || stringField(flow, "outcome") != "neutral" {
				t.Fatalf("persistent flow is not a neutral connection: %#v", flow)
			}
			if stringField(flow, "expires_at") != "" {
				t.Fatalf("persistent flow unexpectedly expires: %#v", flow)
			}
			continue
		}
		if flowID == expiredLogin.ID {
			t.Fatalf("expired activity flow was returned: %#v", flow)
		}
		if flowID == metadataResolve.ID {
			metadataFlowFound = stringField(flow, "phase") == "access" &&
				stringField(flow, "outcome") == "neutral" &&
				stringField(flow, "from_entity_id") == portal.ID &&
				stringField(flow, "to_entity_id") == "server-fallback"
		}
		if strings.HasPrefix(flowID, "internal-") &&
			stringField(flow, "from_entity_id") == "presence-p1" &&
			stringField(flow, "to_entity_id") == "presence-p1" {
			playerPulseFound = true
		}
		if strings.HasPrefix(flowID, "internal-") &&
			stringField(flow, "from_entity_id") == "authman-core" &&
			stringField(flow, "to_entity_id") == "authman-core" {
			corePulseFound = true
		}
		expires := stringField(flow, "expires_at")
		if expires == "" {
			t.Fatalf("flow does not expire with its activity marker: %#v", flow)
		}
		if sourceID := stringField(flow, "from_entity_id"); strings.HasPrefix(sourceID, "activity-") {
			markerExpires := activityExpires[sourceID]
			if markerExpires == "" {
				t.Fatalf("transient source marker is missing for flow: %#v", flow)
			}
			flowExpiry, flowErr := time.Parse(time.RFC3339Nano, expires)
			markerExpiry, markerErr := time.Parse(time.RFC3339Nano, markerExpires)
			if flowErr != nil || markerErr != nil || markerExpiry.Before(flowExpiry) {
				t.Fatalf("source marker expires before its flow: flow=%#v marker_expires=%q", flow, markerExpires)
			}
		}
	}
	if phases["login"] == 0 || phases["transfer"] == 0 || phases["access"] == 0 {
		t.Fatalf("expected login, transfer, and access flows, got %v", phases)
	}
	if phases["transfer"] != 1 {
		t.Fatalf("metadata lookups must not count as transfers, got %v", phases)
	}
	if persistentConnections != 4 || phases["connection"] != 4 {
		t.Fatalf("expected three node and one player persistent connections, got phases=%v persistent=%d", phases, persistentConnections)
	}
	if !metadataFlowFound {
		t.Fatal("protocol 0 target lookup was not rendered as neutral access")
	}
	if !playerPulseFound {
		t.Fatal("repeated audit activity for the active player was not rendered as an internal pulse")
	}
	if !corePulseFound {
		t.Fatal("Core-internal system activity was not rendered as an internal pulse")
	}
	if data["activity_ttl_seconds"] != float64(overviewMapActivityWindow.Seconds()) {
		t.Fatalf("activity_ttl_seconds = %#v", data["activity_ttl_seconds"])
	}
	unlocatedActivities, _ := data["unlocated_activities"].([]any)
	if len(unlocatedActivities) != 0 {
		t.Fatalf("unlocated activities must not use a separate map window: %#v", unlocatedActivities)
	}

	summary, _ := data["summary"].(map[string]any)
	if got := numberField(summary, "players_online"); got != 1 {
		t.Fatalf("players_online = %v, want 1", got)
	}
	activity, _ := summary["activity"].(map[string]any)
	if numberField(activity, "logins") != 2 || numberField(activity, "transfers") != 1 {
		t.Fatalf("unexpected activity summary: %#v", activity)
	}
	unlocated, _ := summary["unlocated"].(map[string]any)
	if numberField(unlocated, "activity") != 0 {
		t.Fatalf("Core-fallback activity counted as unlocated: %#v", unlocated)
	}
	cdnSummary, _ := summary["cdn"].(map[string]any)
	if numberField(cdnSummary, "ready") != 1 {
		t.Fatalf("cdn ready = %v, want 1", numberField(cdnSummary, "ready"))
	}
}

func TestAdminOverviewMapUsesCoreWANFallbackForPrivateNodesAndDrawsFailedPortalAccess(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr: ":0", PublicBaseURL: "http://10.0.0.1",
			AdminUsername: "admin", AdminPassword: "correct admin password",
			IPGeoDataDir: t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	srv.overviewEgressIP = func(context.Context) string { return "4.4.4.4" }
	srv.ipGeo.configure(time.Hour, time.Second)
	srv.ipGeo.externalBatch = func(_ context.Context, ips []string) map[string]ipGeoLookupResult {
		out := make(map[string]ipGeoLookupResult)
		known := map[string]*identity.IPGeo{
			"4.4.4.4": geoAt("4.4.4.4", "DE", 50.11, 8.68),
			"8.8.8.8": geoAt("8.8.8.8", "US", 37.75, -97.82),
			"9.9.9.9": geoAt("9.9.9.9", "JP", 35.68, 139.69),
		}
		for _, ip := range ips {
			if geo := known[ip]; geo != nil {
				out[ip] = ipGeoLookupResult{Geo: geo}
			}
		}
		return out
	}

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := srv.store.UpsertDownstreamServer(ctx, store.DownstreamServer{
		ID: "default", Slug: "default", DisplayName: "Survival", Status: "active",
	}); err != nil {
		t.Fatal(err)
	}
	portal, portalToken, err := srv.nodes.CreateKindForServer(ctx, "Portal", "limbo_portal", "", now)
	if err != nil {
		t.Fatal(err)
	}
	downstream, downstreamToken, err := srv.nodes.CreateKindForServer(ctx, "Survival", "downstream_velocity", "default", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{portalToken, downstreamToken} {
		if _, err := srv.nodes.Heartbeat(ctx, token, node.HeartbeatMetadata{}, now); err != nil {
			t.Fatal(err)
		}
	}
	srv.recordNodeObservedIP(portal.ID, "172.19.0.1", now)
	srv.recordNodeObservedIP(downstream.ID, "172.19.0.1", now)
	if _, err := srv.store.UpsertPresence(ctx, store.PlayerPresence{
		ID: "p1", PassportID: "pass-1", ProfileID: "prof-1", ServerID: "default", NodeID: downstream.ID,
		ProtocolName: "Steve", RemoteAddr: "9.9.9.9:51000", ConnectedAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	failed := audit.NewEvent(now, audit.ActorNode, portal.ID, audit.TargetDownstreamServer, "", "portal.target.resolve_failure", map[string]any{
		"remote_ip": "8.8.8.8", "requested_host": "missing.example", "reason": "no downstream server matched",
	})
	if failed, err = srv.store.AppendAuditEvent(ctx, failed); err != nil {
		t.Fatal(err)
	}

	cookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodGet, "/api/admin/overview/map", "", cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("map status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope api.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data, _ := envelope.Data.(map[string]any)
	entities, _ := data["entities"].([]any)
	locatedNodes := map[string]bool{}
	for _, raw := range entities {
		entity, _ := raw.(map[string]any)
		if id := stringField(entity, "id"); id == portal.ID || id == downstream.ID {
			locatedNodes[id] = stringField(entity, "coordinate_precision") == "core" &&
				numberField(entity, "lat") == 50.11 &&
				numberField(entity, "lon") == 8.68
		}
	}
	if !locatedNodes[portal.ID] || !locatedNodes[downstream.ID] {
		t.Fatalf("private nodes were not placed at Core WAN location: %#v", locatedNodes)
	}

	flows, _ := data["flows"].([]any)
	failedAccess := false
	playerConnection := false
	for _, raw := range flows {
		flow, _ := raw.(map[string]any)
		if stringField(flow, "id") == failed.ID {
			failedAccess = stringField(flow, "phase") == "access" &&
				stringField(flow, "outcome") == "failure" &&
				stringField(flow, "to_entity_id") == portal.ID
		}
		if stringField(flow, "from_entity_id") == "presence-p1" &&
			stringField(flow, "to_entity_id") == downstream.ID {
			playerConnection = true
		}
	}
	if !failedAccess || !playerConnection {
		t.Fatalf("production-shaped flows missing: failed_access=%t player_connection=%t flows=%#v", failedAccess, playerConnection, flows)
	}
}

func TestOverviewMapAuditOutcomeSeparatesSuccessFailureAndNeutral(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name  string
		event audit.Event
		want  string
	}{
		{name: "default success", event: audit.NewEvent(now, audit.ActorAdmin, "admin", audit.TargetSystem, "settings", "admin.settings.update", nil), want: "success"},
		{name: "failure type wins", event: audit.NewEvent(now, audit.ActorNode, "portal", audit.TargetSystem, "target", "portal.target.resolve_failure", map[string]any{"outcome": "neutral"}), want: "failure"},
		{name: "explicit neutral", event: audit.NewEvent(now, audit.ActorSystem, "probe", audit.TargetSystem, "target", "status.probe", map[string]any{"outcome": "informational"}), want: "neutral"},
		{name: "metadata protocol", event: audit.NewEvent(now, audit.ActorNode, "portal", audit.TargetDownstreamServer, "default", "portal.target.resolve", map[string]any{"protocol_version": 0}), want: "neutral"},
		{name: "session protocol", event: audit.NewEvent(now, audit.ActorNode, "portal", audit.TargetDownstreamServer, "default", "portal.target.resolve", map[string]any{"protocol_version": 774}), want: "success"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := overviewMapAuditOutcome(tt.event); got != tt.want {
				t.Fatalf("overviewMapAuditOutcome() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOverviewMapGroupsStablePlayerSourcesWithoutMergingDistinctUUIDs(t *testing.T) {
	now := time.Now().UTC()
	event := func(id string, occurred time.Time, target audit.TargetType, targetID string, eventType string, details map[string]any) audit.Event {
		value := audit.NewEvent(occurred, audit.ActorNode, "portal", target, targetID, eventType, details)
		value.ID = id
		return value
	}
	first := event("1", now.Add(-4*time.Second), audit.TargetPlayer, "passport-a", "player.resolve", map[string]any{
		"remote_ip": "8.8.8.8", "uuid": "11111111-1111-1111-1111-111111111111", "protocol_name": "SharedName",
	})
	repeated := event("2", now.Add(-3*time.Second), audit.TargetProfile, "profile-a", "presence.check", map[string]any{
		"remote_ip": "8.8.8.8", "uuid": "11111111111111111111111111111111", "passport_id": "passport-a", "protocol_name": "SharedName",
	})
	ipOnly := event("3", now.Add(-2*time.Second), audit.TargetDownstreamServer, "default", "portal.target.resolve", map[string]any{
		"remote_ip": "8.8.8.8",
	})
	groups, byEvent := overviewMapGroupAuditActivities(
		[]audit.Event{ipOnly, repeated, first},
		now.Add(-overviewMapActivityWindow),
		map[string]string{"portal": "portal"},
		map[string]string{"portal": "1.1.1.1"},
		map[string]string{"portal": "Portal"},
	)
	if len(groups) != 1 || byEvent[first.ID] != byEvent[repeated.ID] || byEvent[first.ID] != byEvent[ipOnly.ID] {
		t.Fatalf("same player source was split: groups=%d first=%p repeated=%p ip_only=%p", len(groups), byEvent[first.ID], byEvent[repeated.ID], byEvent[ipOnly.ID])
	}

	secondIdentity := event("4", now.Add(-time.Second), audit.TargetPlayer, "passport-b", "player.resolve", map[string]any{
		"remote_ip": "8.8.8.8", "uuid": "22222222-2222-2222-2222-222222222222", "protocol_name": "SharedName",
	})
	ambiguousIPOnly := event("5", now, audit.TargetDownstreamServer, "default", "portal.target.resolve", map[string]any{
		"remote_ip": "8.8.8.8",
	})
	groups, byEvent = overviewMapGroupAuditActivities(
		[]audit.Event{ambiguousIPOnly, secondIdentity, repeated, first},
		now.Add(-overviewMapActivityWindow),
		map[string]string{"portal": "portal"},
		map[string]string{"portal": "1.1.1.1"},
		map[string]string{"portal": "Portal"},
	)
	if byEvent[first.ID] == byEvent[secondIdentity.ID] {
		t.Fatal("distinct UUIDs with the same name and IP were merged")
	}
	if byEvent[ambiguousIPOnly.ID] == byEvent[first.ID] || byEvent[ambiguousIPOnly.ID] == byEvent[secondIdentity.ID] {
		t.Fatal("identity-free event was assigned arbitrarily when an IP had multiple players")
	}
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want two identities plus one ambiguous IP source", len(groups))
	}

	nameOnlyA := event("6", now.Add(-2*time.Second), audit.TargetDownstreamServer, "default", "limbo.login_policy", map[string]any{
		"remote_ip": "9.9.9.9", "username": "OnlyName",
	})
	nameOnlyB := event("7", now.Add(-time.Second), audit.TargetDownstreamServer, "default", "limbo.session.verify_failure", map[string]any{
		"remote_ip": "9.9.9.9", "username": "onlyname",
	})
	groups, byEvent = overviewMapGroupAuditActivities(
		[]audit.Event{nameOnlyB, nameOnlyA},
		now.Add(-overviewMapActivityWindow),
		map[string]string{"portal": "portal"},
		map[string]string{"portal": "1.1.1.1"},
		map[string]string{"portal": "Portal"},
	)
	if len(groups) != 1 || byEvent[nameOnlyA.ID] != byEvent[nameOnlyB.ID] {
		t.Fatalf("case-insensitive name fallback did not deduplicate: groups=%d", len(groups))
	}
}

func TestAdminOverviewMapKeepsOneMarkerAndPulsesRepeatedSource(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr: ":0", PublicBaseURL: "http://10.0.0.1",
			AdminUsername: "admin", AdminPassword: "correct admin password",
			IPGeoDataDir: t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	srv.overviewEgressIP = func(context.Context) string { return "4.4.4.4" }
	srv.ipGeo.configure(time.Hour, time.Second)
	srv.ipGeo.externalBatch = func(_ context.Context, ips []string) map[string]ipGeoLookupResult {
		out := make(map[string]ipGeoLookupResult)
		for _, ip := range ips {
			switch ip {
			case "4.4.4.4":
				out[ip] = ipGeoLookupResult{Geo: geoAt(ip, "DE", 50.11, 8.68)}
			case "208.67.222.222":
				out[ip] = ipGeoLookupResult{Geo: geoAt(ip, "GB", 51.50, -0.12)}
			}
		}
		return out
	}

	ctx := context.Background()
	now := time.Now().UTC()
	first := audit.NewEvent(now.Add(-2*time.Second), audit.ActorAdmin, "stable-admin", audit.TargetSystem, "settings", "admin.settings.read", map[string]any{
		"client_ip": "208.67.222.222", "username": "Map Operator", "outcome": "informational",
	})
	second := audit.NewEvent(now.Add(-time.Second), audit.ActorAdmin, "stable-admin", audit.TargetSystem, "settings", "admin.settings.update", map[string]any{
		"client_ip": "208.67.222.222", "username": "Map Operator",
	})
	if first, _ = srv.store.AppendAuditEvent(ctx, first); first.ID == "" {
		t.Fatal("first audit event has no ID")
	}
	if second, _ = srv.store.AppendAuditEvent(ctx, second); second.ID == "" {
		t.Fatal("second audit event has no ID")
	}

	cookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodGet, "/api/admin/overview/map", "", cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("map status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope api.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data, _ := envelope.Data.(map[string]any)
	entities, _ := data["entities"].([]any)
	sourceID := ""
	sourceCount := 0
	for _, raw := range entities {
		entity, _ := raw.(map[string]any)
		if stringField(entity, "ip") != "208.67.222.222" {
			continue
		}
		sourceCount++
		sourceID = stringField(entity, "id")
		if stringField(entity, "event_type") != "admin.settings.update" {
			t.Fatalf("source marker does not carry latest activity: %#v", entity)
		}
	}
	if sourceCount != 1 || !strings.HasPrefix(sourceID, "activity-") {
		t.Fatalf("stable admin source markers = %d id=%q", sourceCount, sourceID)
	}

	flows, _ := data["flows"].([]any)
	firstRoute := false
	repeatedPulse := false
	for _, raw := range flows {
		flow, _ := raw.(map[string]any)
		switch stringField(flow, "id") {
		case "activity-" + first.ID:
			firstRoute = stringField(flow, "from_entity_id") == sourceID &&
				stringField(flow, "to_entity_id") == "authman-core"
		case "internal-" + second.ID:
			repeatedPulse = stringField(flow, "from_entity_id") == sourceID &&
				stringField(flow, "to_entity_id") == sourceID
		}
	}
	if !firstRoute || !repeatedPulse {
		t.Fatalf("stable source lifecycle missing first route or pulse: first=%t pulse=%t", firstRoute, repeatedPulse)
	}
}

func TestAdminOverviewMapOmitsUnlocatedActivityWithoutCoreLocation(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr: ":0", PublicBaseURL: "http://localhost",
			AdminUsername: "admin", AdminPassword: "correct admin password",
			IPGeoDataDir: t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	srv.overviewEgressIP = func(context.Context) string { return "" }
	now := time.Now().UTC()
	srv.store.AppendAuditEvent(context.Background(), audit.NewEvent(
		now, audit.ActorSystem, "scheduler", audit.TargetSystem, "private", "system.private",
		map[string]any{"remote_ip": "192.168.1.2"},
	))

	cookie, csrf := adminLogin(t, srv)
	rec := requestJSONWithSession(t, srv, http.MethodGet, "/api/admin/overview/map", "", cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("map status = %d body=%s", rec.Code, rec.Body.String())
	}
	var envelope api.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data, _ := envelope.Data.(map[string]any)
	entities, _ := data["entities"].([]any)
	for _, raw := range entities {
		entity, _ := raw.(map[string]any)
		if stringField(entity, "event_type") == "system.private" {
			t.Fatalf("unlocated activity was placed without a Core coordinate: %#v", entity)
		}
	}
	activities, _ := data["unlocated_activities"].([]any)
	if len(activities) != 0 {
		t.Fatalf("unlocated activity leaked into a separate window: %#v", activities)
	}
	summary, _ := data["summary"].(map[string]any)
	unlocated, _ := summary["unlocated"].(map[string]any)
	if numberField(unlocated, "activity") == 0 {
		t.Fatalf("omitted activity was not counted as unlocated: %#v", unlocated)
	}
}

func TestOverviewMapAuditIPPrefersPlayerRemoteIP(t *testing.T) {
	event := audit.NewEvent(time.Now(), audit.ActorNode, "portal", audit.TargetPlayer, "player", "player.resolve", map[string]any{
		"remote_ip": "8.8.8.8:25565",
		"client_ip": "1.1.1.1",
	})
	if got := overviewMapAuditIP(event); got != "8.8.8.8" {
		t.Fatalf("overviewMapAuditIP = %q, want player remote IP", got)
	}

	nested := audit.NewEvent(time.Now(), audit.ActorSystem, "scheduler", audit.TargetSystem, "job", "job.run", map[string]any{
		"metadata": map[string]any{"origin_ip": "2001:4860:4860::8888"},
	})
	if got := overviewMapAuditIP(nested); got != "2001:4860:4860::8888" {
		t.Fatalf("nested overviewMapAuditIP = %q", got)
	}

	invalid := audit.NewEvent(time.Now(), audit.ActorSystem, "scheduler", audit.TargetSystem, "job", "job.run", map[string]any{
		"metadata": map[string]any{"origin_ip": "not-an-ip"},
	})
	if got := overviewMapAuditIP(invalid); got != "" {
		t.Fatalf("invalid overviewMapAuditIP = %q", got)
	}
}

func TestAdminOverviewMapEventStreamPublishesAuditedIP(t *testing.T) {
	srv := New(Options{
		Config: config.Config{
			HTTPAddr: ":0", PublicBaseURL: "http://example.test",
			AdminUsername: "admin", AdminPassword: "correct admin password",
			IPGeoDataDir: t.TempDir(),
		},
		Logger: slog.Default(),
		Store:  store.NewMemory(),
	})
	cookie, _ := adminLogin(t, srv)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpServer.URL+"/api/admin/overview/map/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status=%d content-type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	reader := bufio.NewReader(resp.Body)
	name, _ := readOverviewSSEEvent(t, reader)
	if name != "ready" {
		t.Fatalf("first stream event = %q, want ready", name)
	}

	auditRequest := httptest.NewRequest(http.MethodPost, "/api/admin/settings/smtp", nil)
	auditRequest.Header.Set("X-Forwarded-For", "8.8.8.8")
	srv.audit(auditRequest, audit.ActorAdmin, "admin-1", audit.TargetSystem, "smtp", "admin.smtp.update", nil)

	name, payload := readOverviewSSEEvent(t, reader)
	if name != "audit" {
		t.Fatalf("stream event = %q, want audit", name)
	}
	var notice overviewMapEventNotice
	if err := json.Unmarshal([]byte(payload), &notice); err != nil {
		t.Fatal(err)
	}
	if notice.ID == "" || notice.EventType != "admin.smtp.update" || notice.Occurred.IsZero() {
		t.Fatalf("unexpected notice: %#v", notice)
	}
}

func readOverviewSSEEvent(t *testing.T, reader *bufio.Reader) (string, string) {
	t.Helper()
	name := ""
	data := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return name, data
		}
		if value, ok := strings.CutPrefix(line, "event:"); ok {
			name = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = strings.TrimSpace(value)
		}
	}
}

func stringField(m map[string]any, key string) string {
	if value, ok := m[key].(string); ok {
		return value
	}
	return ""
}

func numberField(m map[string]any, key string) float64 {
	if value, ok := m[key].(float64); ok {
		return value
	}
	return -1
}
