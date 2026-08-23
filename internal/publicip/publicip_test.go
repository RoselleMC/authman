package publicip

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDiscoverSelectsMajorityPublicAddress(t *testing.T) {
	responses := []string{"8.8.8.8\n", "1.1.1.1", "8.8.8.8", "127.0.0.1"}
	endpoints := make([]string, 0, len(responses))
	for _, response := range responses {
		response := response
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(response))
		}))
		t.Cleanup(server.Close)
		endpoints = append(endpoints, server.URL)
	}
	now := time.Date(2026, 7, 24, 0, 0, 0, 0, time.UTC)
	report, err := Discover(context.Background(), http.DefaultClient, endpoints, now)
	if err != nil {
		t.Fatal(err)
	}
	if report.WANIP != "8.8.8.8" || report.SourceCount != 3 || report.ConsensusCount != 2 {
		t.Fatalf("unexpected report: %#v", report)
	}
}

func TestDiscovererKeepsRecentAddressAcrossTransientFailure(t *testing.T) {
	response := "8.8.8.8"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if response == "" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()

	now := time.Date(2026, 7, 24, 0, 0, 0, 0, time.UTC)
	discoverer := NewWithEndpoints(http.DefaultClient, []string{server.URL})
	discoverer.now = func() time.Time { return now }
	first := discoverer.Report(context.Background())
	if first.WANIP != "8.8.8.8" {
		t.Fatalf("first report = %#v", first)
	}

	response = ""
	now = now.Add(discoverer.successTTL + time.Second)
	second := discoverer.Report(context.Background())
	if second.WANIP != "8.8.8.8" || second.LastError == "" {
		t.Fatalf("transient failure discarded recent WAN address: %#v", second)
	}

	now = first.CheckedAt.Add(discoverer.staleTTL + time.Second)
	discoverer.nextProbe = time.Time{}
	third := discoverer.Report(context.Background())
	if third.WANIP != "" {
		t.Fatalf("stale WAN address was retained: %#v", third)
	}
}

func TestAddressClassification(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "10.0.0.1", "172.19.0.1", "192.168.1.1", "100.64.0.1", "203.0.113.1", "::1", "fd00::1"} {
		if IsPublic(address) || !NeedsWANFallback(address) {
			t.Fatalf("%s was not classified as a private or non-routable address", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !IsPublic(address) || NeedsWANFallback(address) {
			t.Fatalf("%s was not classified as public", address)
		}
	}
}
