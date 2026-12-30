package config

import (
	"strings"
	"testing"
)

func TestPDFDefaults(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.PDFEnabled {
		t.Fatal("PDF_ENABLED must default to on")
	}
	if cfg.PDFMaxPages != 200 {
		t.Fatalf("PDF_MAX_PAGES default = %d, want 200", cfg.PDFMaxPages)
	}
	if cfg.PDFMaxBytes != 20<<20 {
		t.Fatalf("PDF_MAX_BYTES default = %d, want 20MiB", cfg.PDFMaxBytes)
	}
	for _, key := range []string{"pdf_enabled", "pdf_max_pages", "pdf_max_bytes"} {
		if _, ok := cfg.Redacted()[key]; !ok {
			t.Fatalf("Redacted() is missing %q", key)
		}
	}
}

func TestPDFOverrides(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{
		"PDF_ENABLED":   "off",
		"PDF_MAX_PAGES": "0",
		"PDF_MAX_BYTES": "8M",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.PDFEnabled {
		t.Fatal("PDF_ENABLED=off ignored")
	}
	if cfg.PDFMaxPages != 0 {
		t.Fatalf("PDF_MAX_PAGES = %d, want 0 (every page)", cfg.PDFMaxPages)
	}
	if cfg.PDFMaxBytes != 8<<20 {
		t.Fatalf("PDF_MAX_BYTES = %d, want 8MiB", cfg.PDFMaxBytes)
	}
	if got := cfg.Redacted()["pdf_max_bytes"]; got != int64(8<<20) {
		t.Fatalf("Redacted pdf_max_bytes = %v", got)
	}
}

func TestPDFRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"pages negative":    {"PDF_MAX_PAGES": "-1"},
		"pages too high":    {"PDF_MAX_PAGES": "2001"},
		"pages not a num":   {"PDF_MAX_PAGES": "many"},
		"bytes too small":   {"PDF_MAX_BYTES": "512K"},
		"bytes too large":   {"PDF_MAX_BYTES": "101M"},
		"bytes not a size":  {"PDF_MAX_BYTES": "lots"},
		"enabled not onoff": {"PDF_ENABLED": "maybe"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFrom(envMap(env)); err == nil {
				t.Fatalf("%v must be rejected", env)
			}
		})
	}
}

// The page cap is validated even with PDF_ENABLED=off: a typo found at startup
// costs less than a PDF that silently parses fewer pages than intended.
func TestPDFLimitsValidatedWhenDisabled(t *testing.T) {
	_, err := LoadFrom(envMap(map[string]string{
		"PDF_ENABLED":   "off",
		"PDF_MAX_PAGES": "9999",
	}))
	if err == nil || !strings.Contains(err.Error(), "PDF_MAX_PAGES") {
		t.Fatalf("expected a PDF_MAX_PAGES error, got %v", err)
	}
}
