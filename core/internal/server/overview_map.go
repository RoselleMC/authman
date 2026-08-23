package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RoselleMC/authman/core/internal/api"
	"github.com/RoselleMC/authman/core/internal/audit"
	"github.com/RoselleMC/authman/core/internal/identity"
	"github.com/RoselleMC/authman/core/internal/node"
	"github.com/RoselleMC/authman/core/internal/store"
	"github.com/RoselleMC/authman/internal/publicip"
)

// The operational overview map is assembled entirely from data the console
// already records: node heartbeats (observed source IP), CDN node status, active
// player presences, and recent audit events. Coordinates come from the shared,
// server-side-cached GeoIP resolver in a single batch lookup — the browser never
// receives more than it already sees on other admin pages, and no per-render
// geolocation happens. Country-only GeoIP results use a clearly identified
// country label point so transient activity is not lost; connection flows are
// only drawn when both endpoints resolve.

const (
	overviewMapWindow            = 30 * time.Minute
	overviewMapActivityWindow    = 45 * time.Second
	overviewMapEventScan         = 2000
	overviewMapPresenceCap       = 5000
	overviewMapPlayerPlace       = 1500
	overviewMapFlowCap           = 1000
	overviewMapCoreResolveTTL    = 10 * time.Minute
	overviewMapCoreFailureRetry  = 5 * time.Minute
	overviewMapCoreLookupTimeout = 2 * time.Second
	overviewMapNodeWANFreshness  = 30 * time.Minute
)

var overviewMapEgressIPEndpoints = publicip.DefaultEndpoints()

type overviewMapCoord struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type overviewMapEntity struct {
	ID                  string          `json:"id"`
	Type                string          `json:"type"`
	Name                string          `json:"name"`
	Status              string          `json:"status"`
	IP                  string          `json:"ip,omitempty"`
	Lat                 float64         `json:"lat"`
	Lon                 float64         `json:"lon"`
	CoordinatePrecision string          `json:"coordinate_precision,omitempty"`
	Geo                 *identity.IPGeo `json:"geo,omitempty"`
	LastSeen            *time.Time      `json:"last_seen,omitempty"`
	Expires             *time.Time      `json:"expires_at,omitempty"`
	ServerID            string          `json:"server_id,omitempty"`
	EventType           string          `json:"event_type,omitempty"`
	Outcome             string          `json:"outcome,omitempty"`
	DestinationLabel    string          `json:"destination_label,omitempty"`
	Metrics             map[string]any  `json:"metrics,omitempty"`
}

type overviewMapUnlocatedActivity struct {
	ID               string            `json:"id"`
	Type             string            `json:"type"`
	Name             string            `json:"name"`
	Status           string            `json:"status"`
	IP               string            `json:"ip"`
	LastSeen         time.Time         `json:"last_seen"`
	Expires          time.Time         `json:"expires_at"`
	EventType        string            `json:"event_type"`
	Outcome          string            `json:"outcome"`
	Destination      *overviewMapCoord `json:"destination,omitempty"`
	DestinationLabel string            `json:"destination_label"`
}

type overviewMapFlow struct {
	ID           string           `json:"id"`
	Phase        string           `json:"phase"`
	Outcome      string           `json:"outcome"`
	Timestamp    time.Time        `json:"ts"`
	From         overviewMapCoord `json:"from"`
	To           overviewMapCoord `json:"to"`
	FromEntityID string           `json:"from_entity_id,omitempty"`
	ToEntityID   string           `json:"to_entity_id,omitempty"`
	FromLabel    string           `json:"from_label,omitempty"`
	ToLabel      string           `json:"to_label,omitempty"`
	Persistent   bool             `json:"persistent,omitempty"`
	Expires      *time.Time       `json:"expires_at,omitempty"`
}

type overviewMapCoreObservation struct {
	Host      string
	IP        string
	CheckedAt time.Time
}

type overviewMapEventNotice struct {
	ID        string    `json:"id"`
	EventType string    `json:"event_type"`
	Occurred  time.Time `json:"occurred_at"`
}

type overviewMapActivityRecord struct {
	Event          audit.Event
	IP             string
	EntityType     string
	StrongAliases  []string
	NameAlias      string
	SourceAlias    string
	ExplicitLabel  string
	ExplicitPlayer bool
}

type overviewMapActivityGroup struct {
	Key     string
	Records []*overviewMapActivityRecord
	Aliases map[string]struct{}
}

type overviewMapEventHub struct {
	mu      sync.Mutex
	clients map[chan overviewMapEventNotice]struct{}
}

func newOverviewMapEventHub() *overviewMapEventHub {
	return &overviewMapEventHub{clients: make(map[chan overviewMapEventNotice]struct{})}
}

func (h *overviewMapEventHub) subscribe() (<-chan overviewMapEventNotice, func()) {
	ch := make(chan overviewMapEventNotice, 1)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if _, ok := h.clients[ch]; ok {
			delete(h.clients, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

func (h *overviewMapEventHub) publish(event audit.Event) {
	notice := overviewMapEventNotice{ID: event.ID, EventType: event.Type, Occurred: event.Occurred.UTC()}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- notice:
		default:
		}
	}
}

// recordNodeObservedIP remains as a narrow helper for callers and tests that
// only have Core's view of the connection.
func (s *Server) recordNodeObservedIP(nodeID string, ip string, now time.Time) {
	s.recordNodeNetworkObservation(nodeID, ip, nil, now)
}

func (s *Server) recordNodeNetworkObservation(nodeID string, observedIP string, report *publicip.Report, now time.Time) {
	nodeID = strings.TrimSpace(nodeID)
	observedIP = overviewMapNormalizeIP(observedIP)
	if nodeID == "" || (observedIP == "" && report == nil) {
		return
	}
	s.nodeObsMu.Lock()
	defer s.nodeObsMu.Unlock()
	if s.nodeObserved == nil {
		s.nodeObserved = make(map[string]nodeObservation)
	}
	observation := s.nodeObserved[nodeID]
	if observedIP != "" {
		observation.ObservedIP = observedIP
		observation.ObservedAt = now.UTC()
	}
	if report != nil {
		network := *report
		network.WANIP = overviewMapNormalizeIP(network.WANIP)
		if network.WANIP != "" && !publicIP(network.WANIP) {
			network.WANIP = ""
			network.LastError = "instance reported a non-public WAN address"
		}
		if network.WANIP == "" {
			network.CheckedAt = time.Time{}
		} else if network.CheckedAt.IsZero() || network.CheckedAt.After(now.Add(5*time.Minute)) {
			network.CheckedAt = now.UTC()
		} else {
			network.CheckedAt = network.CheckedAt.UTC()
		}
		network.SourceCount = max(0, min(network.SourceCount, 100))
		network.ConsensusCount = max(0, min(network.ConsensusCount, network.SourceCount))
		network.LastError = truncateCDNError(network.LastError)
		observation.Network = network
	}
	s.nodeObserved[nodeID] = observation
}

func (s *Server) nodeObservedIP(nodeID string) (string, bool) {
	s.nodeObsMu.RLock()
	defer s.nodeObsMu.RUnlock()
	obs, ok := s.nodeObserved[nodeID]
	return obs.ObservedIP, ok && obs.ObservedIP != ""
}

func (s *Server) nodeNetworkObservation(nodeID string) (nodeObservation, bool) {
	s.nodeObsMu.RLock()
	defer s.nodeObsMu.RUnlock()
	observation, ok := s.nodeObserved[nodeID]
	return observation, ok
}

func (s *Server) effectiveNodeIP(ctx context.Context, nodeID string) (string, string) {
	observation, ok := s.nodeNetworkObservation(nodeID)
	if !ok {
		return "", ""
	}
	if publicIP(observation.ObservedIP) {
		return observation.ObservedIP, "observed"
	}
	now := time.Now().UTC()
	if publicIP(observation.Network.WANIP) &&
		!observation.Network.CheckedAt.IsZero() &&
		now.Sub(observation.Network.CheckedAt) <= overviewMapNodeWANFreshness {
		return observation.Network.WANIP, "instance"
	}
	if publicip.NeedsWANFallback(observation.ObservedIP) {
		if coreIP := s.overviewMapCoreIP(ctx); publicIP(coreIP) {
			return coreIP, "core"
		}
	}
	return "", ""
}

func geoCoordinate(geo *identity.IPGeo) (float64, float64, string, bool) {
	if geo == nil {
		return 0, 0, "", false
	}
	if geo.Latitude != nil && geo.Longitude != nil &&
		*geo.Latitude >= -90 && *geo.Latitude <= 90 &&
		*geo.Longitude >= -180 && *geo.Longitude <= 180 {
		return *geo.Latitude, *geo.Longitude, "", true
	}
	coord, ok := overviewMapCountryCoordinates[strings.ToUpper(strings.TrimSpace(geo.CountryCode))]
	if !ok {
		return 0, 0, "", false
	}
	return coord.Lat, coord.Lon, "country", true
}

func geoCountryLabel(geo *identity.IPGeo) string {
	if geo == nil {
		return ""
	}
	if code := strings.ToUpper(strings.TrimSpace(geo.CountryCode)); code != "" && code != "UN" {
		return code
	}
	return ""
}

func overviewMapAuditIP(event audit.Event) string {
	for _, key := range []string{
		"remote_ip", "player_ip", "portal_remote_ip", "gate_remote_ip",
		"client_ip", "observed_ip", "last_seen_ip", "last_used_ip", "ip",
	} {
		if ip := overviewMapNormalizeIP(detailText(event.Details[key])); ip != "" {
			return ip
		}
	}
	return overviewMapNestedIP(event.Details)
}

func overviewMapNormalizeIP(value string) string {
	value = normalizeClientIPValue(value)
	if parsed := net.ParseIP(value); parsed != nil {
		return parsed.String()
	}
	return ""
}

func overviewMapNestedIP(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			normalized := strings.ToLower(strings.TrimSpace(key))
			if normalized == "ip" || normalized == "ip_address" ||
				strings.HasSuffix(normalized, "_ip") || strings.HasSuffix(normalized, ".ip") ||
				strings.HasSuffix(normalized, "_ip_address") {
				if ip := overviewMapNormalizeIP(detailText(typed[key])); ip != "" {
					return ip
				}
			}
		}
		for _, key := range keys {
			if ip := overviewMapNestedIP(typed[key]); ip != "" {
				return ip
			}
		}
	case []any:
		for _, item := range typed {
			if ip := overviewMapNestedIP(item); ip != "" {
				return ip
			}
		}
	case identity.IPGeo:
		return overviewMapNormalizeIP(typed.IP)
	case *identity.IPGeo:
		if typed != nil {
			return overviewMapNormalizeIP(typed.IP)
		}
	}
	return ""
}

func overviewMapAuditOutcome(event audit.Event) string {
	outcomes := []string{
		strings.ToLower(strings.TrimSpace(event.Outcome)),
		strings.ToLower(detailText(event.Details["outcome"])),
	}
	for _, outcome := range outcomes {
		if outcome == "failure" || outcome == "failed" || outcome == "rejected" || outcome == "denied" {
			return "failure"
		}
	}
	typeName := strings.ToLower(event.Type)
	if strings.Contains(typeName, "failure") || strings.Contains(typeName, "failed") || strings.Contains(typeName, "reject") || strings.Contains(typeName, "denied") {
		return "failure"
	}
	for _, outcome := range outcomes {
		if outcome == "neutral" || outcome == "info" || outcome == "informational" || outcome == "read" || outcome == "observed" {
			return "neutral"
		}
	}
	if event.Type == "portal.target.resolve" &&
		(intValue(event.Details["protocol_version"], -1) == 0 || intValue(event.Details["protocol"], -1) == 0) {
		return "neutral"
	}
	return "success"
}

func overviewMapAuditLabel(event audit.Event, entityType string, nodeNames map[string]string) string {
	if entityType == "player" {
		for _, key := range []string{"protocol_name", "username", "requested_username", "premium_name", "name"} {
			if value := detailText(event.Details[key]); value != "" {
				return value
			}
		}
		if value := strings.TrimSpace(event.TargetID); value != "" {
			return value
		}
	}
	if event.ActorType == audit.ActorNode {
		if value := strings.TrimSpace(nodeNames[event.ActorID]); value != "" {
			return value
		}
	}
	if value := strings.TrimSpace(event.Type); value != "" {
		return value
	}
	return "audit activity"
}

func overviewMapAuditEntityType(event audit.Event, sourceIP string, nodeTypes map[string]string, nodeIPs map[string]string) string {
	if overviewMapNormalizeIP(detailText(event.Details["remote_ip"])) != "" ||
		overviewMapNormalizeIP(detailText(event.Details["player_ip"])) != "" ||
		event.ActorType == audit.ActorPlayer {
		return "player"
	}
	if event.ActorType == audit.ActorNode {
		if observed := normalizeClientIPValue(nodeIPs[event.ActorID]); observed != "" && observed != sourceIP {
			switch event.Target {
			case audit.TargetPlayer, audit.TargetPassport, audit.TargetProfile, audit.TargetPortalSession:
				return "player"
			}
		}
		if entityType := nodeTypes[event.ActorID]; entityType != "" {
			return entityType
		}
	}
	return "other"
}

func overviewMapIdentityValue(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func overviewMapUUIDIdentity(value string) string {
	normalized := strings.ReplaceAll(overviewMapIdentityValue(value), "-", "")
	if len(normalized) != 32 {
		return ""
	}
	decoded, err := hex.DecodeString(normalized)
	if err != nil || len(decoded) != 16 {
		return ""
	}
	return normalized
}

func overviewMapAppendAlias(aliases []string, seen map[string]struct{}, prefix string, value string) []string {
	value = overviewMapIdentityValue(value)
	if value == "" {
		return aliases
	}
	alias := prefix + value
	if _, exists := seen[alias]; exists {
		return aliases
	}
	seen[alias] = struct{}{}
	return append(aliases, alias)
}

func overviewMapPlayerName(event audit.Event) string {
	for _, key := range []string{"protocol_name", "username", "requested_username", "premium_name", "name"} {
		if value := strings.TrimSpace(detailText(event.Details[key])); value != "" {
			return value
		}
	}
	return ""
}

func overviewMapActivityRecordFor(
	event audit.Event,
	ip string,
	nodeTypes map[string]string,
	nodeIPs map[string]string,
	nodeNames map[string]string,
) *overviewMapActivityRecord {
	entityType := overviewMapAuditEntityType(event, ip, nodeTypes, nodeIPs)
	record := &overviewMapActivityRecord{
		Event:          event,
		IP:             ip,
		EntityType:     entityType,
		ExplicitPlayer: entityType == "player",
	}
	seen := make(map[string]struct{})
	if record.ExplicitPlayer {
		for _, key := range []string{"uuid", "premium_uuid", "claimed_uuid", "mojang_uuid"} {
			if value := overviewMapUUIDIdentity(detailText(event.Details[key])); value != "" {
				record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:uuid:", value)
			}
		}
		record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:profile:", detailText(event.Details["profile_id"]))
		record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:passport:", detailText(event.Details["passport_id"]))
		record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:id:", detailText(event.Details["player_id"]))
		record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:presence:", detailText(event.Details["presence_id"]))
		switch event.Target {
		case audit.TargetProfile:
			record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:profile:", event.TargetID)
		case audit.TargetPassport:
			record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:passport:", event.TargetID)
		case audit.TargetPlayer:
			record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:id:", event.TargetID)
		}
		if event.ActorType == audit.ActorPlayer {
			record.StrongAliases = overviewMapAppendAlias(record.StrongAliases, seen, "player:id:", event.ActorID)
		}
		if name := overviewMapPlayerName(event); name != "" {
			record.ExplicitLabel = name
			record.NameAlias = "player:name:" + overviewMapIdentityValue(name) + "\x00" + ip
		}
		if len(record.StrongAliases) == 0 && record.NameAlias == "" {
			record.SourceAlias = "source:ip:" + ip
		}
		return record
	}

	switch event.ActorType {
	case audit.ActorNode:
		record.SourceAlias = "actor:node:" + overviewMapIdentityValue(event.ActorID)
		record.ExplicitLabel = strings.TrimSpace(nodeNames[event.ActorID])
	case audit.ActorAdmin:
		record.SourceAlias = "actor:admin:" + overviewMapIdentityValue(event.ActorID)
		for _, key := range []string{"username", "identifier"} {
			if value := strings.TrimSpace(detailText(event.Details[key])); value != "" {
				record.ExplicitLabel = value
				break
			}
		}
	case audit.ActorSystem:
		record.SourceAlias = "actor:system:" + overviewMapIdentityValue(event.ActorID)
	default:
		record.SourceAlias = "actor:" + overviewMapIdentityValue(string(event.ActorType)) + ":" + overviewMapIdentityValue(event.ActorID)
	}
	if strings.HasSuffix(record.SourceAlias, ":") {
		record.SourceAlias = "source:ip:" + ip
	}
	return record
}

type overviewMapActivityDisjointSet struct {
	parent []int
	rank   []uint8
}

func newOverviewMapActivityDisjointSet(size int) *overviewMapActivityDisjointSet {
	parent := make([]int, size)
	for i := range parent {
		parent[i] = i
	}
	return &overviewMapActivityDisjointSet{parent: parent, rank: make([]uint8, size)}
}

func (set *overviewMapActivityDisjointSet) find(index int) int {
	if set.parent[index] != index {
		set.parent[index] = set.find(set.parent[index])
	}
	return set.parent[index]
}

func (set *overviewMapActivityDisjointSet) union(left int, right int) {
	left = set.find(left)
	right = set.find(right)
	if left == right {
		return
	}
	if set.rank[left] < set.rank[right] {
		left, right = right, left
	}
	set.parent[right] = left
	if set.rank[left] == set.rank[right] {
		set.rank[left]++
	}
}

func overviewMapSingleRoot(roots map[int]struct{}) (int, bool) {
	if len(roots) != 1 {
		return 0, false
	}
	for root := range roots {
		return root, true
	}
	return 0, false
}

func overviewMapSingleString(values map[string]struct{}) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	for value := range values {
		return value, true
	}
	return "", false
}

func overviewMapActivityAliasPriority(alias string) int {
	switch {
	case strings.HasPrefix(alias, "player:uuid:"):
		return 0
	case strings.HasPrefix(alias, "player:profile:"):
		return 1
	case strings.HasPrefix(alias, "player:passport:"):
		return 2
	case strings.HasPrefix(alias, "player:id:"):
		return 3
	case strings.HasPrefix(alias, "player:presence:"):
		return 4
	case strings.HasPrefix(alias, "player:name:"):
		return 5
	case strings.HasPrefix(alias, "actor:"):
		return 6
	default:
		return 7
	}
}

func overviewMapStrongPlayerAlias(alias string) bool {
	return strings.HasPrefix(alias, "player:uuid:") ||
		strings.HasPrefix(alias, "player:profile:") ||
		strings.HasPrefix(alias, "player:passport:") ||
		strings.HasPrefix(alias, "player:id:") ||
		strings.HasPrefix(alias, "player:presence:")
}

func overviewMapCanonicalActivityKey(aliases map[string]struct{}) string {
	keys := make([]string, 0, len(aliases))
	for alias := range aliases {
		if alias != "" {
			keys = append(keys, alias)
		}
	}
	sort.Slice(keys, func(i int, j int) bool {
		leftPriority := overviewMapActivityAliasPriority(keys[i])
		rightPriority := overviewMapActivityAliasPriority(keys[j])
		if leftPriority != rightPriority {
			return leftPriority < rightPriority
		}
		return keys[i] < keys[j]
	})
	if len(keys) == 0 {
		return "source:unknown"
	}
	return keys[0]
}

func overviewMapActivityEntityID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "activity-" + hex.EncodeToString(sum[:12])
}

func overviewMapGroupAuditActivities(
	events []audit.Event,
	since time.Time,
	nodeTypes map[string]string,
	nodeIPs map[string]string,
	nodeNames map[string]string,
) ([]*overviewMapActivityGroup, map[string]*overviewMapActivityGroup) {
	records := make([]*overviewMapActivityRecord, 0)
	for _, event := range events {
		if event.Occurred.Before(since) {
			continue
		}
		ip := overviewMapAuditIP(event)
		if ip == "" {
			continue
		}
		records = append(records, overviewMapActivityRecordFor(event, ip, nodeTypes, nodeIPs, nodeNames))
	}
	if len(records) == 0 {
		return nil, map[string]*overviewMapActivityGroup{}
	}

	set := newOverviewMapActivityDisjointSet(len(records))
	strongOwner := make(map[string]int)
	sourceOwner := make(map[string]int)
	for index, record := range records {
		for _, alias := range record.StrongAliases {
			if owner, exists := strongOwner[alias]; exists {
				set.union(index, owner)
			} else {
				strongOwner[alias] = index
			}
		}
		if !record.ExplicitPlayer && record.SourceAlias != "" {
			if owner, exists := sourceOwner[record.SourceAlias]; exists {
				set.union(index, owner)
			} else {
				sourceOwner[record.SourceAlias] = index
			}
		}
	}

	strongRootsByName := make(map[string]map[int]struct{})
	for index, record := range records {
		if !record.ExplicitPlayer || record.NameAlias == "" || len(record.StrongAliases) == 0 {
			continue
		}
		roots := strongRootsByName[record.NameAlias]
		if roots == nil {
			roots = make(map[int]struct{})
			strongRootsByName[record.NameAlias] = roots
		}
		roots[set.find(index)] = struct{}{}
	}
	nameOnlyOwner := make(map[string]int)
	for index, record := range records {
		if !record.ExplicitPlayer || record.NameAlias == "" || len(record.StrongAliases) != 0 {
			continue
		}
		if root, unique := overviewMapSingleRoot(strongRootsByName[record.NameAlias]); unique {
			set.union(index, root)
			continue
		}
		if owner, exists := nameOnlyOwner[record.NameAlias]; exists {
			set.union(index, owner)
		} else {
			nameOnlyOwner[record.NameAlias] = index
		}
	}

	strongRootsByIP := make(map[string]map[int]struct{})
	for index, record := range records {
		if !record.ExplicitPlayer || len(record.StrongAliases) == 0 {
			continue
		}
		roots := strongRootsByIP[record.IP]
		if roots == nil {
			roots = make(map[int]struct{})
			strongRootsByIP[record.IP] = roots
		}
		roots[set.find(index)] = struct{}{}
	}
	ipOnlyOwner := make(map[string]int)
	for index, record := range records {
		if !record.ExplicitPlayer || len(record.StrongAliases) != 0 || record.NameAlias != "" {
			continue
		}
		if root, unique := overviewMapSingleRoot(strongRootsByIP[record.IP]); unique {
			set.union(index, root)
			continue
		}
		if owner, exists := ipOnlyOwner[record.IP]; exists {
			set.union(index, owner)
		} else {
			ipOnlyOwner[record.IP] = index
		}
	}

	byRoot := make(map[int]*overviewMapActivityGroup)
	for index, record := range records {
		root := set.find(index)
		group := byRoot[root]
		if group == nil {
			group = &overviewMapActivityGroup{Aliases: make(map[string]struct{})}
			byRoot[root] = group
		}
		group.Records = append(group.Records, record)
		for _, alias := range record.StrongAliases {
			group.Aliases[alias] = struct{}{}
		}
		if record.NameAlias != "" {
			group.Aliases[record.NameAlias] = struct{}{}
		}
		if record.SourceAlias != "" {
			group.Aliases[record.SourceAlias] = struct{}{}
		}
	}

	groups := make([]*overviewMapActivityGroup, 0, len(byRoot))
	byEventID := make(map[string]*overviewMapActivityGroup, len(records))
	for _, group := range byRoot {
		group.Key = overviewMapCanonicalActivityKey(group.Aliases)
		sort.SliceStable(group.Records, func(i int, j int) bool {
			if group.Records[i].Event.Occurred.Equal(group.Records[j].Event.Occurred) {
				return group.Records[i].Event.ID > group.Records[j].Event.ID
			}
			return group.Records[i].Event.Occurred.After(group.Records[j].Event.Occurred)
		})
		for _, record := range group.Records {
			byEventID[record.Event.ID] = group
		}
		groups = append(groups, group)
	}
	sort.Slice(groups, func(i int, j int) bool {
		return groups[i].Records[0].Event.Occurred.After(groups[j].Records[0].Event.Occurred)
	})
	return groups, byEventID
}

func overviewMapPresenceAliases(presence store.PlayerPresence) []string {
	aliases := make([]string, 0, 7)
	seen := make(map[string]struct{})
	if uuid := overviewMapUUIDIdentity(presence.UUID); uuid != "" {
		aliases = overviewMapAppendAlias(aliases, seen, "player:uuid:", uuid)
	}
	aliases = overviewMapAppendAlias(aliases, seen, "player:profile:", presence.ProfileID)
	aliases = overviewMapAppendAlias(aliases, seen, "player:passport:", presence.PassportID)
	aliases = overviewMapAppendAlias(aliases, seen, "player:presence:", presence.ID)
	aliases = overviewMapAppendAlias(aliases, seen, "player:id:", presence.ProfileID)
	aliases = overviewMapAppendAlias(aliases, seen, "player:id:", presence.PassportID)
	if name := overviewMapIdentityValue(presence.ProtocolName); name != "" {
		aliases = append(aliases, "player:name:"+name+"\x00"+normalizeClientIPValue(presence.RemoteAddr))
	}
	if ip := normalizeClientIPValue(presence.RemoteAddr); ip != "" {
		aliases = append(aliases, "source:ip:"+ip)
	}
	return aliases
}

func overviewMapActivityPhase(event audit.Event) string {
	switch {
	case event.Type == "player.resolve", event.Type == "player.resolve_failure",
		strings.HasPrefix(event.Type, "limbo."), strings.HasPrefix(event.Type, "offline."):
		return "login"
	case event.Type == "portal.target.resolve", event.Type == "portal.target.resolve_failure",
		strings.HasPrefix(event.Type, "transfer_grant."):
		return "transfer"
	case strings.HasPrefix(event.Type, "presence."):
		return "connection"
	default:
		return "access"
	}
}

func overviewMapNodeEntityType(kind string) string {
	switch node.NormalizeKind(kind) {
	case "limbo_portal":
		return "portal"
	case "cdn":
		return "cdn"
	default:
		return "downstream"
	}
}

func overviewMapEventDestination(
	event audit.Event,
	nodeCoords map[string]overviewMapCoord,
	serverCoords map[string]overviewMapCoord,
	serverEntityIDs map[string]string,
	nodeNames map[string]string,
	coreCoord *overviewMapCoord,
) (overviewMapCoord, string, string, bool) {
	if event.Target == audit.TargetNode {
		if coord, ok := nodeCoords[event.TargetID]; ok {
			return coord, nodeNames[event.TargetID], event.TargetID, true
		}
		return overviewMapCoord{}, "", "", false
	}
	if event.Target == audit.TargetDownstreamServer {
		if coord, ok := serverCoords[event.TargetID]; ok {
			return coord, event.TargetID, serverEntityIDs[event.TargetID], true
		}
		return overviewMapCoord{}, "", "", false
	}
	if serverID := detailText(event.Details["server_id"]); serverID != "" {
		if coord, ok := serverCoords[serverID]; ok {
			return coord, serverID, serverEntityIDs[serverID], true
		}
		return overviewMapCoord{}, "", "", false
	}
	if event.ActorType == audit.ActorNode {
		if coord, ok := nodeCoords[event.ActorID]; ok {
			return coord, nodeNames[event.ActorID], event.ActorID, true
		}
		return overviewMapCoord{}, "", "", false
	}
	if coreCoord != nil {
		return *coreCoord, "Authman Core", "authman-core", true
	}
	return overviewMapCoord{}, "", "", false
}

func overviewMapEventDestinationLabel(event audit.Event, nodeNames map[string]string) string {
	if event.Target == audit.TargetNode {
		if name := strings.TrimSpace(nodeNames[event.TargetID]); name != "" {
			return name
		}
		if target := strings.TrimSpace(event.TargetID); target != "" {
			return target
		}
	}
	if event.Target == audit.TargetDownstreamServer {
		if target := strings.TrimSpace(event.TargetID); target != "" {
			return target
		}
	}
	if serverID := detailText(event.Details["server_id"]); serverID != "" {
		return serverID
	}
	if event.ActorType == audit.ActorNode {
		if name := strings.TrimSpace(nodeNames[event.ActorID]); name != "" {
			return name
		}
		if actor := strings.TrimSpace(event.ActorID); actor != "" {
			return actor
		}
	}
	return "Authman Core"
}

func (s *Server) overviewMapCoreIP(ctx context.Context) string {
	parsed, err := url.Parse(strings.TrimSpace(s.cfg.PublicBaseURL))
	host := ""
	if err == nil {
		host = strings.TrimSpace(parsed.Hostname())
	}
	if net.ParseIP(host) != nil && publicIP(host) {
		return overviewMapNormalizeIP(host)
	}

	now := time.Now().UTC()
	s.overviewCoreMu.Lock()
	defer s.overviewCoreMu.Unlock()
	if s.overviewCore.Host == host && !s.overviewCore.CheckedAt.IsZero() {
		ttl := overviewMapCoreResolveTTL
		if s.overviewCore.IP == "" {
			ttl = overviewMapCoreFailureRetry
		}
		if now.Sub(s.overviewCore.CheckedAt) < ttl {
			return s.overviewCore.IP
		}
	}

	lookupCtx, cancel := context.WithTimeout(ctx, overviewMapCoreLookupTimeout)
	defer cancel()
	selected := s.discoverOverviewMapEgressIP(lookupCtx)
	if selected == "" && host != "" && net.ParseIP(host) == nil {
		addresses, _ := net.DefaultResolver.LookupIP(lookupCtx, "ip", host)
		for _, address := range addresses {
			candidate := address.String()
			if !publicIP(candidate) {
				continue
			}
			if selected == "" || address.To4() != nil {
				selected = candidate
			}
			if address.To4() != nil {
				break
			}
		}
	}
	if selected == "" && s.overviewCore.Host == host && s.overviewCore.IP != "" {
		selected = s.overviewCore.IP
	}
	s.overviewCore = overviewMapCoreObservation{Host: host, IP: selected, CheckedAt: now}
	return selected
}

func (s *Server) discoverOverviewMapEgressIP(ctx context.Context) string {
	if s.overviewEgressIP != nil {
		if ip := overviewMapNormalizeIP(s.overviewEgressIP(ctx)); publicIP(ip) {
			return ip
		}
		return ""
	}
	baseClient := s.ipGeo.externalClient()
	clients := []*http.Client{baseClient}
	if baseTransport, ok := baseClient.Transport.(*http.Transport); ok {
		ipv4Transport := baseTransport.Clone()
		dialer := &net.Dialer{Timeout: overviewMapCoreLookupTimeout, KeepAlive: 30 * time.Second}
		ipv4Transport.DialContext = func(ctx context.Context, _ string, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", address)
		}
		clients = append(clients, &http.Client{Timeout: baseClient.Timeout, Transport: ipv4Transport})
	}

	probeCount := len(overviewMapEgressIPEndpoints) * len(clients)
	results := make(chan string, probeCount)
	for _, client := range clients {
		for _, endpoint := range overviewMapEgressIPEndpoints {
			go func(client *http.Client, endpoint string) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
				if err != nil {
					results <- ""
					return
				}
				req.Header.Set("User-Agent", "Authman-OverviewMap/1")
				resp, err := client.Do(req)
				if err != nil {
					results <- ""
					return
				}
				body, readErr := io.ReadAll(io.LimitReader(resp.Body, 256))
				_ = resp.Body.Close()
				if readErr != nil || resp.StatusCode != http.StatusOK {
					results <- ""
					return
				}
				ip := overviewMapNormalizeIP(strings.TrimSpace(string(body)))
				if !publicIP(ip) {
					ip = ""
				}
				results <- ip
			}(client, endpoint)
		}
	}
	for range probeCount {
		select {
		case <-ctx.Done():
			return ""
		case ip := <-results:
			if ip != "" {
				return ip
			}
		}
	}
	return ""
}

func (s *Server) handleAdminOverviewMapEvents(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdmin(r, false); err != nil {
		api.WriteError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		api.WriteError(w, api.NewError(http.StatusInternalServerError, "overview.stream_unsupported", "streaming is not supported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	events, unsubscribe := s.overviewEvents.subscribe()
	defer unsubscribe()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("event: ready\ndata: {}\n\n"))
	flusher.Flush()

	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			_, _ = w.Write([]byte(": keepalive\n\n"))
			flusher.Flush()
		case notice, open := <-events:
			if !open {
				return
			}
			payload, err := json.Marshal(notice)
			if err != nil {
				continue
			}
			_, _ = w.Write([]byte("event: audit\ndata: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			flusher.Flush()
		}
	}
}

func (s *Server) handleAdminOverviewMap(w http.ResponseWriter, r *http.Request) {
	if _, err := s.requireAdmin(r, false); err != nil {
		api.WriteError(w, err)
		return
	}
	ctx := r.Context()
	now := time.Now().UTC()
	since := now.Add(-overviewMapWindow)
	activitySince := now.Add(-overviewMapActivityWindow)

	nodes := s.nodes.List(ctx)
	servers := s.store.ListDownstreamServers(ctx)
	presences := s.store.ListActivePresences(ctx, overviewMapPresenceCap)
	events := s.store.ListAuditEvents(ctx, overviewMapEventScan)
	mapPresences := presences
	if len(mapPresences) > overviewMapPlayerPlace {
		mapPresences = mapPresences[:overviewMapPlayerPlace]
	}

	// Collect every IP that needs a coordinate so we resolve them in one cached
	// batch instead of one lookup per render.
	ipSet := make(map[string]struct{})
	coreIP := s.overviewMapCoreIP(ctx)
	if coreIP != "" {
		ipSet[coreIP] = struct{}{}
	}
	type pendingNode struct {
		n        node.Node
		kind     string
		ip       string
		ipSource string
		cdn      *store.CDNNodeStatus
		config   map[string]any
	}
	type pendingServer struct {
		server store.DownstreamServer
		ip     string
	}
	pending := make([]pendingNode, 0, len(nodes))
	pendingServers := make([]pendingServer, 0, len(servers))
	nodeName := make(map[string]string, len(nodes))
	nodeType := make(map[string]string, len(nodes))
	nodeIP := make(map[string]string, len(nodes))
	for _, n := range nodes {
		if n.Disabled {
			continue
		}
		kind := node.NormalizeKind(n.Mode)
		nodeName[n.ID] = n.Name
		nodeType[n.ID] = overviewMapNodeEntityType(kind)
		config := s.nodeRuntimeConfig(ctx, n)
		pn := pendingNode{n: n, kind: kind, config: config}
		pn.ip, pn.ipSource = s.effectiveNodeIP(ctx, n.ID)
		if kind == "cdn" {
			if status, err := s.store.GetCDNNodeStatus(ctx, n.ID); err == nil {
				pn.cdn = &status
				if pn.ip == "" && publicIP(status.ObservedIP) {
					pn.ip = status.ObservedIP
					pn.ipSource = "instance"
				}
			}
		}
		if pn.ip != "" {
			ipSet[pn.ip] = struct{}{}
			nodeIP[n.ID] = normalizeClientIPValue(pn.ip)
		}
		pending = append(pending, pn)
	}
	for _, server := range servers {
		target := store.DownstreamTargetFromServer(server)
		ip := overviewMapNormalizeIP(target.TransferHost)
		if ip == "" {
			ip = overviewMapNormalizeIP(target.Host)
		}
		if ip != "" {
			ipSet[ip] = struct{}{}
		}
		pendingServers = append(pendingServers, pendingServer{server: server, ip: ip})
	}
	for _, p := range mapPresences {
		if ip := normalizeClientIPValue(p.RemoteAddr); ip != "" {
			ipSet[ip] = struct{}{}
		}
	}
	for _, ev := range events {
		if ev.Occurred.Before(activitySince) {
			continue
		}
		if ip := overviewMapAuditIP(ev); ip != "" {
			ipSet[ip] = struct{}{}
		}
	}
	ips := make([]string, 0, len(ipSet))
	for ip := range ipSet {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	geos := s.lookupIPGeoBatch(ctx, ips)

	entities := make([]overviewMapEntity, 0, len(pending)+len(presences)+len(events))
	nodeCoord := make(map[string]overviewMapCoord)
	serverCoord := make(map[string]overviewMapCoord)
	serverEntityID := make(map[string]string)
	var coreCoord *overviewMapCoord
	coreGeo := geos[coreIP]
	if coreGeo != nil {
		if lat, lon, precision, located := geoCoordinate(coreGeo); located {
			coord := overviewMapCoord{Lat: lat, Lon: lon}
			coreCoord = &coord
			entities = append(entities, overviewMapEntity{
				ID: "authman-core", Type: "core", Name: "Authman Core", Status: "online",
				IP: coreIP, Lat: lat, Lon: lon, CoordinatePrecision: precision, Geo: coreGeo,
			})
		}
	}

	var portalsTotal, portalsOnline, downTotal, downOnline, cdnTotal, cdnReady int
	var nodesOnline, nodesStale, unlocatedNodes int
	var cdnActiveTransfers int
	var cdnEgress int64
	cdnManifestRevision, _ := s.currentCDNManifestRevision(ctx)

	for _, pn := range pending {
		var detected *identity.IPGeo
		if pn.kind == "cdn" && pn.cdn != nil {
			detected = pn.cdn.Geo
		}
		if detected == nil && pn.ip != "" {
			detected = geos[pn.ip]
		}
		geo := effectiveCDNNodeGeo(pn.config, detected)
		lat, lon, precision, located := geoCoordinate(geo)
		if located && pn.ipSource == "core" &&
			!strings.EqualFold(stringValue(pn.config["location_mode"], "auto"), "manual") {
			precision = "core"
		}
		state := nodeStatus(pn.n)
		online := state == "active"
		if online {
			nodesOnline++
		} else {
			nodesStale++
		}

		entType := overviewMapNodeEntityType(pn.kind)
		status := "online"
		if !online {
			status = "stale"
		}
		metrics := map[string]any{}
		switch pn.kind {
		case "limbo_portal":
			portalsTotal++
			if online {
				portalsOnline++
			}
		case "downstream_velocity":
			downTotal++
			if online {
				downOnline++
			}
			if pn.n.ServerID != "" {
				if st, ok := s.store.GetDownstreamServerStatus(ctx, pn.n.ServerID); ok {
					metrics["online_players"] = st.OnlinePlayers
					metrics["max_players"] = st.MaxPlayers
				}
			}
		case "cdn":
			cdnTotal++
			if pn.cdn != nil {
				statusData := cdnNodeStatusMap(*pn.cdn, pn.config, cdnManifestRevision)
				reachable := boolValue(statusData["reachable"], false)
				ready := boolValue(statusData["ready"], false)
				metrics["active_transfers"] = pn.cdn.ActiveTransfers
				metrics["egress_bytes_per_second"] = pn.cdn.EgressBytesPerSecond
				metrics["cached_bytes"] = pn.cdn.CachedBytes
				metrics["cached_assets"] = pn.cdn.CachedAssets
				metrics["reachable"] = reachable
				total := pn.cdn.CompletedTransfers + pn.cdn.FailedTransfers
				if total > 0 {
					metrics["success_rate"] = float64(pn.cdn.CompletedTransfers) / float64(total)
				}
				cdnActiveTransfers += pn.cdn.ActiveTransfers
				cdnEgress += pn.cdn.EgressBytesPerSecond
				if ready {
					cdnReady++
				} else if online {
					status = "degraded"
				}
			} else if online {
				metrics["reachable"] = false
				status = "degraded"
			}
		}
		if len(metrics) == 0 {
			metrics = nil
		}
		if !located {
			unlocatedNodes++
			continue
		}
		nodeCoord[pn.n.ID] = overviewMapCoord{Lat: lat, Lon: lon}
		if pn.kind == "downstream_velocity" && pn.n.ServerID != "" {
			coord := overviewMapCoord{Lat: lat, Lon: lon}
			serverCoord[pn.n.ServerID] = coord
			serverEntityID[pn.n.ServerID] = pn.n.ID
			if server, err := s.store.GetDownstreamServer(ctx, pn.n.ServerID); err == nil {
				serverCoord[server.ID] = coord
				serverCoord[server.Slug] = coord
				serverEntityID[server.ID] = pn.n.ID
				serverEntityID[server.Slug] = pn.n.ID
			}
		}
		ip := pn.ip
		if ip == "" && geo != nil {
			ip = geo.IP
		}
		entities = append(entities, overviewMapEntity{
			ID:                  pn.n.ID,
			Type:                entType,
			Name:                pn.n.Name,
			Status:              status,
			IP:                  ip,
			Lat:                 lat,
			Lon:                 lon,
			CoordinatePrecision: precision,
			Geo:                 geo,
			LastSeen:            pn.n.LastHeartbeatAt,
			ServerID:            pn.n.ServerID,
			Metrics:             metrics,
		})
	}

	// A configured downstream location is a fallback for servers whose Velocity
	// node is absent or only observable through a private address.
	for _, pendingServer := range pendingServers {
		server := pendingServer.server
		if _, located := serverCoord[server.ID]; located {
			continue
		}
		detected := geos[pendingServer.ip]
		geo := effectiveDeploymentLocationGeo(server.PortalConfig, detected)
		lat, lon, precision, located := geoCoordinate(geo)
		if !located {
			continue
		}
		coord := overviewMapCoord{Lat: lat, Lon: lon}
		serverCoord[server.ID] = coord
		serverCoord[server.Slug] = coord
		entityID := "server-" + server.ID
		serverEntityID[server.ID] = entityID
		serverEntityID[server.Slug] = entityID
		statusData := s.effectiveDownstreamStatus(ctx, server.ID, now)
		status := "online"
		if statusData.Stale || server.Status == "disabled" {
			status = "stale"
		}
		ip := pendingServer.ip
		if ip == "" && geo != nil {
			ip = geo.IP
		}
		entities = append(entities, overviewMapEntity{
			ID:                  entityID,
			Type:                "downstream",
			Name:                server.DisplayName,
			Status:              status,
			IP:                  ip,
			Lat:                 lat,
			Lon:                 lon,
			CoordinatePrecision: precision,
			Geo:                 geo,
			ServerID:            server.ID,
			Metrics: map[string]any{
				"online_players": statusData.OnlinePlayers,
				"max_players":    statusData.MaxPlayers,
			},
		})
	}

	flows := make([]overviewMapFlow, 0, overviewMapFlowCap+len(pending)+len(mapPresences))
	if coreCoord != nil {
		for _, pn := range pending {
			coord, located := nodeCoord[pn.n.ID]
			if !located || nodeStatus(pn.n) != "active" {
				continue
			}
			connectedAt := now
			if pn.n.LastHeartbeatAt != nil {
				connectedAt = pn.n.LastHeartbeatAt.UTC()
			}
			flows = append(flows, overviewMapFlow{
				ID: "connection-core-node-" + pn.n.ID, Phase: "connection", Outcome: "neutral", Timestamp: connectedAt,
				From: coord, To: *coreCoord,
				FromEntityID: pn.n.ID, ToEntityID: "authman-core",
				FromLabel: pn.n.Name, ToLabel: "Authman Core",
				Persistent: true,
			})
		}
	}

	playersOnline := len(presences)
	placedPlayers := 0
	unlocatedPlayers := 0
	presenceCoords := make(map[string]overviewMapCoord)
	presenceNames := make(map[string]string)
	presenceIDsByAlias := make(map[string]map[string]struct{})
	for _, p := range mapPresences {
		ip := normalizeClientIPValue(p.RemoteAddr)
		geo := geos[ip]
		lat, lon, precision, located := geoCoordinate(geo)
		if !located {
			unlocatedPlayers++
			continue
		}
		placedPlayers++
		name := strings.TrimSpace(p.ProtocolName)
		if name == "" {
			name = p.ProfileID
		}
		connectedAt := p.ConnectedAt
		entityID := "presence-" + p.ID
		coord := overviewMapCoord{Lat: lat, Lon: lon}
		presenceCoords[entityID] = coord
		presenceNames[entityID] = name
		for _, alias := range overviewMapPresenceAliases(p) {
			ids := presenceIDsByAlias[alias]
			if ids == nil {
				ids = make(map[string]struct{})
				presenceIDsByAlias[alias] = ids
			}
			ids[entityID] = struct{}{}
		}
		entities = append(entities, overviewMapEntity{
			ID:                  entityID,
			Type:                "player",
			Name:                name,
			Status:              "online",
			IP:                  ip,
			Lat:                 lat,
			Lon:                 lon,
			CoordinatePrecision: precision,
			Geo:                 geo,
			LastSeen:            &connectedAt,
			ServerID:            p.ServerID,
		})
		target, targetLocated := serverCoord[p.ServerID]
		toLabel := p.ServerID
		toEntityID := serverEntityID[p.ServerID]
		if !targetLocated && p.NodeID != "" {
			target, targetLocated = nodeCoord[p.NodeID]
			toLabel = nodeName[p.NodeID]
			toEntityID = p.NodeID
		}
		if targetLocated {
			flows = append(flows, overviewMapFlow{
				ID: "connection-player-server-" + p.ID, Phase: "connection", Outcome: "neutral", Timestamp: connectedAt,
				From: coord, To: target,
				FromEntityID: entityID, ToEntityID: toEntityID,
				FromLabel: name, ToLabel: toLabel,
				Persistent: true,
			})
		}
	}

	activityCoord := make(map[string]overviewMapCoord)
	activityEntityID := make(map[string]string)
	activitySourceName := make(map[string]string)
	activityCoreFallback := make(map[string]bool)
	activityRepeated := make(map[string]bool)
	unlocatedActivities := make([]overviewMapUnlocatedActivity, 0)
	unlocatedActivity := 0
	activityGroups, _ := overviewMapGroupAuditActivities(events, activitySince.Add(-overviewMapActivityWindow), nodeType, nodeIP, nodeName)
	for _, group := range activityGroups {
		if len(group.Records) == 0 {
			continue
		}
		latest := group.Records[0]
		if latest.Event.Occurred.Before(activitySince) {
			continue
		}
		activeRecords := []*overviewMapActivityRecord{latest}
		previous := latest
		for _, record := range group.Records[1:] {
			if previous.Event.Occurred.Sub(record.Event.Occurred) > overviewMapActivityWindow {
				break
			}
			activeRecords = append(activeRecords, record)
			previous = record
		}
		activeAliases := make(map[string]struct{})
		for _, record := range activeRecords {
			for _, alias := range record.StrongAliases {
				activeAliases[alias] = struct{}{}
			}
			if record.NameAlias != "" {
				activeAliases[record.NameAlias] = struct{}{}
			}
			if record.SourceAlias != "" {
				activeAliases[record.SourceAlias] = struct{}{}
			}
		}
		entityType := latest.EntityType
		for _, record := range activeRecords {
			if record.ExplicitPlayer {
				entityType = "player"
				break
			}
		}
		name := ""
		for _, record := range activeRecords {
			if record.ExplicitLabel != "" {
				name = record.ExplicitLabel
				break
			}
		}
		if name == "" {
			name = overviewMapAuditLabel(latest.Event, entityType, nodeName)
		}

		sourceEntityID := ""
		sourceCoord := overviewMapCoord{}
		sourceCoreFallback := false
		sourceExists := false

		presenceCandidates := make(map[string]struct{})
		hasStrongPlayerAlias := false
		for alias := range activeAliases {
			if overviewMapStrongPlayerAlias(alias) {
				hasStrongPlayerAlias = true
				break
			}
		}
		for alias := range activeAliases {
			if hasStrongPlayerAlias &&
				(strings.HasPrefix(alias, "player:name:") || strings.HasPrefix(alias, "source:ip:")) {
				continue
			}
			for candidate := range presenceIDsByAlias[alias] {
				presenceCandidates[candidate] = struct{}{}
			}
		}
		if candidate, unique := overviewMapSingleString(presenceCandidates); unique {
			if coord, located := presenceCoords[candidate]; located {
				sourceEntityID = candidate
				sourceCoord = coord
				sourceExists = true
				if presenceName := presenceNames[candidate]; presenceName != "" {
					name = presenceName
				}
			}
		}

		if !sourceExists {
			nodeCandidates := make(map[string]struct{})
			for _, record := range activeRecords {
				if record.ExplicitPlayer || record.Event.ActorType != audit.ActorNode {
					continue
				}
				if _, located := nodeCoord[record.Event.ActorID]; located {
					nodeCandidates[record.Event.ActorID] = struct{}{}
				}
			}
			if candidate, unique := overviewMapSingleString(nodeCandidates); unique {
				sourceEntityID = candidate
				sourceCoord = nodeCoord[candidate]
				sourceExists = true
				if nodeLabel := nodeName[candidate]; nodeLabel != "" {
					name = nodeLabel
				}
			}
		}

		if !sourceExists && latest.Event.ActorType == audit.ActorSystem && coreCoord != nil {
			sourceEntityID = "authman-core"
			sourceCoord = *coreCoord
			sourceCoreFallback = true
			sourceExists = true
			name = "Authman Core"
		}

		var locationRecord *overviewMapActivityRecord
		var sourceGeo *identity.IPGeo
		precision := ""
		if !sourceExists {
			for _, record := range activeRecords {
				geo := geos[record.IP]
				lat, lon, candidatePrecision, located := geoCoordinate(geo)
				if located {
					locationRecord = record
					sourceGeo = geo
					sourceCoord = overviewMapCoord{Lat: lat, Lon: lon}
					precision = candidatePrecision
					break
				}
				if coreCoord != nil {
					locationRecord = record
					sourceGeo = coreGeo
					sourceCoord = *coreCoord
					precision = "core"
					sourceCoreFallback = true
					break
				}
			}
			if locationRecord == nil {
				for _, record := range activeRecords {
					if !record.Event.Occurred.Before(activitySince) {
						unlocatedActivity++
					}
				}
				continue
			}
			sourceEntityID = overviewMapActivityEntityID(group.Key)
		}

		firstEventID := ""
		if !sourceExists {
			oldest := activeRecords[len(activeRecords)-1]
			if !oldest.Event.Occurred.Before(activitySince) {
				firstEventID = oldest.Event.ID
			}
			occurred := latest.Event.Occurred
			expires := occurred.Add(overviewMapActivityWindow)
			entities = append(entities, overviewMapEntity{
				ID:                  sourceEntityID,
				Type:                entityType,
				Name:                name,
				Status:              "recent",
				IP:                  latest.IP,
				Lat:                 sourceCoord.Lat,
				Lon:                 sourceCoord.Lon,
				CoordinatePrecision: precision,
				Geo:                 sourceGeo,
				LastSeen:            &occurred,
				Expires:             &expires,
				EventType:           latest.Event.Type,
				Outcome:             overviewMapAuditOutcome(latest.Event),
				DestinationLabel:    overviewMapEventDestinationLabel(latest.Event, nodeName),
			})
		}

		for _, record := range activeRecords {
			if record.Event.Occurred.Before(activitySince) {
				continue
			}
			eventID := record.Event.ID
			activityCoord[eventID] = sourceCoord
			activityEntityID[eventID] = sourceEntityID
			activitySourceName[eventID] = name
			activityCoreFallback[eventID] = sourceCoreFallback
			activityRepeated[eventID] = sourceExists || eventID != firstEventID
		}
	}

	var logins, transfers, failures int
	transientFlowCount := 0
	for _, ev := range events {
		if ev.Occurred.Before(since) {
			continue
		}
		switch ev.Type {
		case "player.resolve":
			if detailText(ev.Details["kind"]) == "limbo_portal" {
				logins++
			}
		case "portal.target.resolve":
			if overviewMapAuditOutcome(ev) != "neutral" {
				transfers++
			}
		}
		if overviewMapAuditOutcome(ev) == "failure" {
			failures++
		}
		// The 30-minute window feeds aggregate counters, while map activity is
		// intentionally transient. Never return a visual flow after the source
		// activity marker has expired.
		if ev.Occurred.Before(activitySince) {
			continue
		}
		if transientFlowCount >= overviewMapFlowCap {
			continue
		}
		sourceCoord, sourceLocated := activityCoord[ev.ID]
		sourceEntityID := activityEntityID[ev.ID]
		fromLabel := activitySourceName[ev.ID]
		if fromLabel == "" && activityCoreFallback[ev.ID] {
			fromLabel = "Authman Core"
		}
		expires := ev.Occurred.Add(overviewMapActivityWindow)
		if activityRepeated[ev.ID] && ev.Type != "portal.target.resolve" {
			if !sourceLocated || sourceEntityID == "" {
				continue
			}
			flows = append(flows, overviewMapFlow{
				ID: "internal-" + ev.ID, Phase: overviewMapActivityPhase(ev), Outcome: overviewMapAuditOutcome(ev), Timestamp: ev.Occurred,
				From: sourceCoord, To: sourceCoord,
				FromEntityID: sourceEntityID, ToEntityID: sourceEntityID,
				FromLabel: fromLabel, ToLabel: fromLabel,
				Expires: &expires,
			})
			transientFlowCount++
			continue
		}
		specialFlow := false
		switch ev.Type {
		case "player.resolve", "player.resolve_failure":
			if detailText(ev.Details["kind"]) != "limbo_portal" {
				break
			}
			portal, ok := nodeCoord[ev.ActorID]
			if !sourceLocated || !ok {
				break
			}
			flows = append(flows, overviewMapFlow{
				ID: ev.ID, Phase: "login", Outcome: overviewMapAuditOutcome(ev), Timestamp: ev.Occurred,
				From: sourceCoord, To: portal,
				FromEntityID: sourceEntityID, ToEntityID: ev.ActorID,
				FromLabel: fromLabel, ToLabel: nodeName[ev.ActorID],
				Expires: &expires,
			})
			transientFlowCount++
			specialFlow = true
		case "limbo.session.verify_failure":
			portal, ok := nodeCoord[ev.ActorID]
			if !sourceLocated || !ok {
				break
			}
			flows = append(flows, overviewMapFlow{
				ID: ev.ID, Phase: "login", Outcome: "failure", Timestamp: ev.Occurred,
				From: sourceCoord, To: portal,
				FromEntityID: sourceEntityID, ToEntityID: ev.ActorID,
				FromLabel: fromLabel, ToLabel: nodeName[ev.ActorID],
				Expires: &expires,
			})
			transientFlowCount++
			specialFlow = true
		case "portal.target.resolve":
			portal, ok := nodeCoord[ev.ActorID]
			downstream, ok2 := serverCoord[ev.TargetID]
			if !ok || !ok2 {
				break
			}
			outcome := overviewMapAuditOutcome(ev)
			phase := "transfer"
			if outcome == "neutral" {
				phase = "access"
			}
			flows = append(flows, overviewMapFlow{
				ID: ev.ID, Phase: phase, Outcome: outcome, Timestamp: ev.Occurred,
				From: portal, To: downstream,
				FromEntityID: ev.ActorID, ToEntityID: serverEntityID[ev.TargetID],
				FromLabel: nodeName[ev.ActorID], ToLabel: ev.TargetID,
				Expires: &expires,
			})
			transientFlowCount++
			specialFlow = true
		case "portal.target.resolve_failure":
			portal, ok := nodeCoord[ev.ActorID]
			if !sourceLocated || !ok {
				break
			}
			flows = append(flows, overviewMapFlow{
				ID: ev.ID, Phase: "access", Outcome: "failure", Timestamp: ev.Occurred,
				From: sourceCoord, To: portal,
				FromEntityID: sourceEntityID, ToEntityID: ev.ActorID,
				FromLabel: fromLabel, ToLabel: nodeName[ev.ActorID],
				Expires: &expires,
			})
			transientFlowCount++
			specialFlow = true
		}
		if specialFlow || transientFlowCount >= overviewMapFlowCap {
			continue
		}
		if !sourceLocated || sourceEntityID == "" {
			continue
		}
		to, toLabel, toEntityID, ok := overviewMapEventDestination(ev, nodeCoord, serverCoord, serverEntityID, nodeName, coreCoord)
		if !ok {
			continue
		}
		flows = append(flows, overviewMapFlow{
			ID: "activity-" + ev.ID, Phase: overviewMapActivityPhase(ev), Outcome: overviewMapAuditOutcome(ev), Timestamp: ev.Occurred,
			From: sourceCoord, To: to,
			FromEntityID: sourceEntityID, ToEntityID: toEntityID,
			FromLabel: fromLabel, ToLabel: toLabel,
			Expires: &expires,
		})
		transientFlowCount++
	}

	var geoTotal, geoReady, geoError int
	for _, src := range s.store.ListIPGeoSources(ctx) {
		geoTotal++
		switch src.Status {
		case store.IPGeoSourceReady:
			geoReady++
		case store.IPGeoSourceError:
			geoError++
		}
	}

	api.WriteJSON(w, http.StatusOK, map[string]any{
		"generated_at":         now,
		"window_seconds":       int(overviewMapWindow.Seconds()),
		"activity_ttl_seconds": int(overviewMapActivityWindow.Seconds()),
		"summary": map[string]any{
			"players_online": playersOnline,
			"players_shown":  placedPlayers,
			"nodes":          map[string]any{"total": nodesOnline + nodesStale, "online": nodesOnline, "stale": nodesStale},
			"portals":        map[string]any{"total": portalsTotal, "online": portalsOnline},
			"downstreams":    map[string]any{"total": downTotal, "online": downOnline},
			"cdn": map[string]any{
				"total": cdnTotal, "ready": cdnReady,
				"active_transfers":        cdnActiveTransfers,
				"egress_bytes_per_second": cdnEgress,
			},
			"activity":    map[string]any{"logins": logins, "transfers": transfers, "failures": failures},
			"geo_sources": map[string]any{"total": geoTotal, "ready": geoReady, "error": geoError},
			"located":     len(entities),
			"unlocated":   map[string]any{"nodes": unlocatedNodes, "players": unlocatedPlayers, "activity": unlocatedActivity},
		},
		"entities":             entities,
		"flows":                flows,
		"unlocated_activities": unlocatedActivities,
	}, nil)
}
