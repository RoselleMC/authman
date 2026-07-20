package agent

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

type Config struct {
	CoreURL   string
	NodeToken string
	Listen    string
	DataDir   string
	Name      string
}

func LoadConfig() (Config, error) {
	config := Config{
		CoreURL:   strings.TrimRight(strings.TrimSpace(os.Getenv("AUTHMAN_CORE_URL")), "/"),
		NodeToken: strings.TrimSpace(os.Getenv("AUTHMAN_NODE_TOKEN")),
		Listen:    envOr("AUTHMAN_CDN_LISTEN", ":8080"),
		DataDir:   envOr("AUTHMAN_CDN_DATA_DIR", "/var/lib/authman-cdn"),
		Name:      strings.TrimSpace(os.Getenv("AUTHMAN_CDN_NAME")),
	}
	if config.CoreURL == "" {
		return Config{}, fmt.Errorf("AUTHMAN_CORE_URL is required")
	}
	parsed, err := url.Parse(config.CoreURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return Config{}, fmt.Errorf("AUTHMAN_CORE_URL must be a valid HTTP(S) URL")
	}
	if config.NodeToken == "" {
		return Config{}, fmt.Errorf("AUTHMAN_NODE_TOKEN is required")
	}
	return config, nil
}

func envOr(key string, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
