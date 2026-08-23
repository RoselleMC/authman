package server

import (
	"fmt"
	"math"
	"strings"

	"github.com/RoselleMC/authman/core/internal/identity"
)

var deploymentLocationConfigKeys = []string{
	"location_mode",
	"location_country_code",
	"location_country",
	"location_region",
	"location_city",
	"location_latitude",
	"location_longitude",
}

func defaultDeploymentLocationConfig() map[string]any {
	return map[string]any{
		"location_mode":         "auto",
		"location_country_code": "",
		"location_country":      "",
		"location_region":       "",
		"location_city":         "",
		"location_latitude":     nil,
		"location_longitude":    nil,
	}
}

func normalizeDeploymentLocationConfig(input map[string]any) (map[string]any, error) {
	out := defaultDeploymentLocationConfig()
	mode := strings.ToLower(strings.TrimSpace(stringValue(input["location_mode"], "auto")))
	if mode != "auto" && mode != "manual" {
		return nil, fmt.Errorf("location mode must be auto or manual")
	}
	out["location_mode"] = mode

	countryCode := strings.ToUpper(strings.TrimSpace(stringValue(input["location_country_code"], "")))
	if countryCode != "" && len(countryCode) != 2 {
		return nil, fmt.Errorf("location country code must be a two-letter country code")
	}
	out["location_country_code"] = countryCode
	for _, key := range []string{"location_country", "location_region", "location_city"} {
		out[key] = strings.TrimSpace(stringValue(input[key], ""))
	}

	latitude, hasLatitude, err := deploymentLocationFloat(input["location_latitude"])
	if err != nil {
		return nil, fmt.Errorf("location latitude must be a number")
	}
	if hasLatitude && (latitude < -90 || latitude > 90) {
		return nil, fmt.Errorf("location latitude must be between -90 and 90")
	}
	longitude, hasLongitude, err := deploymentLocationFloat(input["location_longitude"])
	if err != nil {
		return nil, fmt.Errorf("location longitude must be a number")
	}
	if hasLongitude && (longitude < -180 || longitude > 180) {
		return nil, fmt.Errorf("location longitude must be between -180 and 180")
	}
	if hasLatitude != hasLongitude {
		return nil, fmt.Errorf("location latitude and longitude must be provided together")
	}
	if hasLatitude {
		out["location_latitude"] = latitude
		out["location_longitude"] = longitude
	}
	if mode == "manual" && !hasLatitude && countryCode == "" {
		return nil, fmt.Errorf("manual location requires coordinates or a country code")
	}
	return out, nil
}

func normalizeRuntimeDeploymentLocation(input map[string]any) (map[string]any, error) {
	out := cloneAnyMap(input)
	location, err := normalizeDeploymentLocationConfig(input)
	if err != nil {
		return nil, err
	}
	copyDeploymentLocationConfig(out, location)
	return out, nil
}

func copyDeploymentLocationConfig(target map[string]any, source map[string]any) {
	for _, key := range deploymentLocationConfigKeys {
		target[key] = source[key]
	}
}

func effectiveDeploymentLocationGeo(config map[string]any, detected *identity.IPGeo) *identity.IPGeo {
	if !strings.EqualFold(stringValue(config["location_mode"], "auto"), "manual") {
		return detected
	}
	geo := &identity.IPGeo{Locales: map[string]identity.IPGeoLocale{}}
	if detected != nil {
		geo.IP = detected.IP
		geo.ISP = detected.ISP
		geo.ASN = detected.ASN
	}
	geo.CountryCode = strings.ToUpper(strings.TrimSpace(stringValue(config["location_country_code"], "")))
	geo.Locales["en"] = identity.IPGeoLocale{
		Country: strings.TrimSpace(stringValue(config["location_country"], "")),
		Region:  strings.TrimSpace(stringValue(config["location_region"], "")),
		City:    strings.TrimSpace(stringValue(config["location_city"], "")),
	}
	if latitude, ok, _ := deploymentLocationFloat(config["location_latitude"]); ok {
		geo.Latitude = &latitude
	}
	if longitude, ok, _ := deploymentLocationFloat(config["location_longitude"]); ok {
		geo.Longitude = &longitude
	}
	return geo
}

func deploymentLocationFloat(value any) (float64, bool, error) {
	if value == nil {
		return 0, false, nil
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
		return 0, false, nil
	}
	parsed := cdnFloatValue(value, math.NaN())
	if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false, fmt.Errorf("invalid number")
	}
	return parsed, true, nil
}
