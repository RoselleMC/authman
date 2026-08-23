package server

import (
	"testing"

	"github.com/RoselleMC/authman/core/internal/identity"
)

func TestNormalizeDeploymentLocationConfig(t *testing.T) {
	auto, err := normalizeDeploymentLocationConfig(nil)
	if err != nil || auto["location_mode"] != "auto" {
		t.Fatalf("auto location = %#v, err=%v", auto, err)
	}

	manual, err := normalizeDeploymentLocationConfig(map[string]any{
		"location_mode": "MANUAL", "location_country_code": "au",
		"location_latitude": "-33.8688", "location_longitude": 151.2093,
	})
	if err != nil {
		t.Fatal(err)
	}
	if manual["location_mode"] != "manual" || manual["location_country_code"] != "AU" || manual["location_latitude"] != -33.8688 {
		t.Fatalf("manual location = %#v", manual)
	}

	invalid := []map[string]any{
		{"location_mode": "fixed"},
		{"location_mode": "manual"},
		{"location_mode": "manual", "location_country_code": "AUS"},
		{"location_mode": "manual", "location_latitude": 1},
		{"location_mode": "manual", "location_latitude": 91, "location_longitude": 1},
		{"location_mode": "manual", "location_latitude": 1, "location_longitude": "east"},
	}
	for _, input := range invalid {
		if _, err := normalizeDeploymentLocationConfig(input); err == nil {
			t.Fatalf("invalid location accepted: %#v", input)
		}
	}
}

func TestEffectiveDeploymentLocationGeo(t *testing.T) {
	detected := geoAt("10.0.0.1", "UN", 1, 2)
	detected.ISP = "Private transit"
	manual := effectiveDeploymentLocationGeo(map[string]any{
		"location_mode": "manual", "location_country_code": "JP", "location_country": "Japan",
		"location_region": "Tokyo", "location_city": "Tokyo", "location_latitude": 35.6762, "location_longitude": 139.6503,
	}, detected)
	if manual == nil || manual.CountryCode != "JP" || manual.Latitude == nil || *manual.Latitude != 35.6762 || manual.ISP != detected.ISP || manual.IP != detected.IP {
		t.Fatalf("effective manual geo = %#v", manual)
	}

	auto := effectiveDeploymentLocationGeo(map[string]any{"location_mode": "auto"}, detected)
	if auto != detected {
		t.Fatalf("automatic location did not preserve detected geo: %#v", auto)
	}

	countryOnly := effectiveDeploymentLocationGeo(map[string]any{
		"location_mode": "manual", "location_country_code": "DE",
	}, &identity.IPGeo{IP: "192.168.1.10"})
	if _, _, precision, ok := geoCoordinate(countryOnly); !ok || precision != "country" {
		t.Fatalf("country-only manual location was not placeable: %#v", countryOnly)
	}
}
