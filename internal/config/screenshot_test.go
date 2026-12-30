package config

import (
	"testing"
	"time"
)

func TestScreenshotSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// On by default: the endpoint answers 503 on its own when no browser is
	// configured, which is more useful than a route that silently does not exist.
	if !cfg.ScreenshotEnabled {
		t.Fatal("SCREENSHOT_ENABLED must default to on")
	}
	if cfg.ScreenshotTTL != 10*time.Minute || cfg.ScreenshotTimeout != 20*time.Second || cfg.ScreenshotMaxBytes != 8<<20 {
		t.Fatalf("screenshot defaults = ttl %s, timeout %s, bytes %d",
			cfg.ScreenshotTTL, cfg.ScreenshotTimeout, cfg.ScreenshotMaxBytes)
	}

	cfg, err = LoadFrom(envMap(map[string]string{
		"SCREENSHOT_ENABLED":   "off",
		"SCREENSHOT_TTL":       "2m",
		"SCREENSHOT_TIMEOUT":   "30s",
		"SCREENSHOT_MAX_BYTES": "4M",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ScreenshotEnabled {
		t.Fatal("SCREENSHOT_ENABLED=off ignored")
	}
	if cfg.ScreenshotTTL != 2*time.Minute || cfg.ScreenshotTimeout != 30*time.Second || cfg.ScreenshotMaxBytes != 4<<20 {
		t.Fatalf("screenshot overrides = %s, %s, %d", cfg.ScreenshotTTL, cfg.ScreenshotTimeout, cfg.ScreenshotMaxBytes)
	}

	red := cfg.Redacted()
	for _, key := range []string{"screenshot_enabled", "screenshot_ttl", "screenshot_timeout", "screenshot_max_bytes"} {
		if _, ok := red[key]; !ok {
			t.Fatalf("Redacted() is missing %q", key)
		}
	}
}

func TestScreenshotSettingsRejectInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"negative ttl":    {"SCREENSHOT_TTL": "-1m"},
		"ttl too long":    {"SCREENSHOT_TTL": "25h"},
		"bad ttl":         {"SCREENSHOT_TTL": "soon"},
		"timeout too low": {"SCREENSHOT_TIMEOUT": "4s"},
		"timeout high":    {"SCREENSHOT_TIMEOUT": "61s"},
		"bad timeout":     {"SCREENSHOT_TIMEOUT": "20"},
		// A bare number is KiB, so 0 is the only way under the 64KiB floor.
		"bytes too low":  {"SCREENSHOT_MAX_BYTES": "0"},
		"bytes too high": {"SCREENSHOT_MAX_BYTES": "17M"},
		"bad enabled":    {"SCREENSHOT_ENABLED": "maybe"},
	}
	for name, env := range cases {
		if _, err := LoadFrom(envMap(env)); err == nil {
			t.Errorf("%s: expected an error for %v", name, env)
		}
	}
}

// TestScreenshotTTLZeroDisablesCaching documents that 0 is a supported value: it
// is the switch that turns the cache off without turning the endpoint off.
func TestScreenshotTTLZeroDisablesCaching(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{"SCREENSHOT_TTL": "0"}))
	if err != nil {
		t.Fatalf("SCREENSHOT_TTL=0 rejected: %v", err)
	}
	if cfg.ScreenshotTTL != 0 {
		t.Fatalf("SCREENSHOT_TTL = %s, want 0", cfg.ScreenshotTTL)
	}
}
