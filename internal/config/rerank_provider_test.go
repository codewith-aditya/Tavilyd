package config

import (
	"strings"
	"testing"
)

// TestRerankProvider pins the BM25-only switch that docker-compose.minimal.yml
// relies on: the full stack keeps the cross-encoder default, the minimal profile
// can turn it off, and a typo is refused at startup instead of silently ranking
// with the wrong backend.
func TestRerankProvider(t *testing.T) {
	t.Run("default is tei", func(t *testing.T) {
		cfg, err := LoadFrom(envMap(map[string]string{}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.RerankProvider != "tei" {
			t.Fatalf("RerankProvider = %q, want tei", cfg.RerankProvider)
		}
	})

	t.Run("none is accepted case-insensitively", func(t *testing.T) {
		cfg, err := LoadFrom(envMap(map[string]string{"RERANK_PROVIDER": "NONE"}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.RerankProvider != "none" {
			t.Fatalf("RerankProvider = %q, want none", cfg.RerankProvider)
		}
		if got, _ := cfg.Redacted()["rerank_provider"].(string); got != "none" {
			t.Fatalf("Redacted()[rerank_provider] = %q, want none", got)
		}
	})

	t.Run("unknown provider is rejected by name", func(t *testing.T) {
		for _, bad := range []string{"bm25", "off", "tei-only"} {
			_, err := LoadFrom(envMap(map[string]string{"RERANK_PROVIDER": bad}))
			if err == nil {
				t.Fatalf("RERANK_PROVIDER=%q was accepted", bad)
			}
			if !strings.Contains(err.Error(), "RERANK_PROVIDER") {
				t.Fatalf("error does not name RERANK_PROVIDER: %v", err)
			}
		}
	})
}
