package publicip

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultProbeTimeout = 3 * time.Second
	defaultSuccessTTL   = 10 * time.Minute
	defaultFailureTTL   = time.Minute
	defaultStaleTTL     = 30 * time.Minute
)

var defaultEndpoints = []string{
	"https://checkip.amazonaws.com",
	"https://api.ipify.org",
	"https://icanhazip.com",
	"https://ifconfig.me/ip",
	"https://ident.me",
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
}

// Report is sent by Authman instances with node heartbeats. CheckedAt records
// the last successful probe so Core can expire a stale WAN address.
type Report struct {
	WANIP          string    `json:"wan_ip,omitempty"`
	CheckedAt      time.Time `json:"checked_at,omitempty"`
	SourceCount    int       `json:"source_count,omitempty"`
	ConsensusCount int       `json:"consensus_count,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
}

// Discoverer caches multi-source WAN discovery so normal heartbeat intervals do
// not turn into repeated calls to public endpoints.
type Discoverer struct {
	client    *http.Client
	endpoints []string

	mu         sync.Mutex
	report     Report
	nextProbe  time.Time
	now        func() time.Time
	probeLimit time.Duration
	successTTL time.Duration
	failureTTL time.Duration
	staleTTL   time.Duration
}

func New(client *http.Client) *Discoverer {
	return NewWithEndpoints(client, defaultEndpoints)
}

func NewWithEndpoints(client *http.Client, endpoints []string) *Discoverer {
	if client == nil {
		client = &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				TLSHandshakeTimeout:   2 * time.Second,
				ResponseHeaderTimeout: 2 * time.Second,
				IdleConnTimeout:       30 * time.Second,
			},
		}
	}
	clean := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint = strings.TrimSpace(endpoint); endpoint != "" {
			clean = append(clean, endpoint)
		}
	}
	return &Discoverer{
		client:     client,
		endpoints:  clean,
		now:        time.Now,
		probeLimit: defaultProbeTimeout,
		successTTL: defaultSuccessTTL,
		failureTTL: defaultFailureTTL,
		staleTTL:   defaultStaleTTL,
	}
}

func DefaultEndpoints() []string {
	return append([]string(nil), defaultEndpoints...)
}

func (d *Discoverer) Report(ctx context.Context) Report {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now().UTC()
	if now.Before(d.nextProbe) {
		return d.report
	}
	probeCtx, cancel := context.WithTimeout(ctx, d.probeLimit)
	defer cancel()
	report, err := Discover(probeCtx, d.client, d.endpoints, now)
	if err == nil {
		d.report = report
		d.nextProbe = now.Add(d.successTTL)
		return d.report
	}

	previous := d.report
	previous.LastError = err.Error()
	previous.SourceCount = 0
	previous.ConsensusCount = 0
	if previous.WANIP != "" && (previous.CheckedAt.IsZero() || now.Sub(previous.CheckedAt) > d.staleTTL) {
		previous.WANIP = ""
		previous.CheckedAt = time.Time{}
	}
	d.report = previous
	d.nextProbe = now.Add(d.failureTTL)
	return d.report
}

func Discover(ctx context.Context, client *http.Client, endpoints []string, checkedAt time.Time) (Report, error) {
	if client == nil {
		return Report{}, errors.New("public IP HTTP client is unavailable")
	}
	if len(endpoints) == 0 {
		return Report{}, errors.New("public IP endpoints are unavailable")
	}
	type result struct {
		ip string
	}
	results := make(chan result, len(endpoints))
	for _, endpoint := range endpoints {
		go func(endpoint string) {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				results <- result{}
				return
			}
			request.Header.Set("Accept", "text/plain")
			request.Header.Set("User-Agent", "Authman-PublicIP/1")
			response, err := client.Do(request)
			if err != nil {
				results <- result{}
				return
			}
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 256))
			_ = response.Body.Close()
			if readErr != nil || response.StatusCode != http.StatusOK {
				results <- result{}
				return
			}
			ip := Normalize(strings.TrimSpace(string(body)))
			if !IsPublic(ip) {
				ip = ""
			}
			results <- result{ip: ip}
		}(endpoint)
	}

	votes := make(map[string]int)
	valid := 0
	for range endpoints {
		select {
		case <-ctx.Done():
			if valid == 0 {
				return Report{}, errors.New("public IP discovery timed out")
			}
			return selectReport(votes, valid, checkedAt), nil
		case candidate := <-results:
			if candidate.ip == "" {
				continue
			}
			valid++
			votes[candidate.ip]++
		}
	}
	if valid == 0 {
		return Report{}, errors.New("public IP discovery returned no valid address")
	}
	return selectReport(votes, valid, checkedAt), nil
}

func selectReport(votes map[string]int, sourceCount int, checkedAt time.Time) Report {
	candidates := make([]string, 0, len(votes))
	for candidate := range votes {
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool {
		leftVotes, rightVotes := votes[candidates[i]], votes[candidates[j]]
		if leftVotes != rightVotes {
			return leftVotes > rightVotes
		}
		left, _ := netip.ParseAddr(candidates[i])
		right, _ := netip.ParseAddr(candidates[j])
		if left.Is4() != right.Is4() {
			return left.Is4()
		}
		return candidates[i] < candidates[j]
	})
	selected := candidates[0]
	return Report{
		WANIP:          selected,
		CheckedAt:      checkedAt.UTC(),
		SourceCount:    sourceCount,
		ConsensusCount: votes[selected],
	}
}

func Normalize(raw string) string {
	address, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return address.Unmap().String()
}

func IsPublic(raw string) bool {
	address, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// NeedsWANFallback identifies valid but non-public addresses such as loopback,
// container, RFC1918 and carrier-grade NAT endpoints.
func NeedsWANFallback(raw string) bool {
	address, err := netip.ParseAddr(strings.TrimSpace(raw))
	return err == nil && !IsPublic(address.Unmap().String())
}
