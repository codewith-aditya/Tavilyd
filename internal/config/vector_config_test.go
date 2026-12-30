package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestVectorStoreSettings covers the semantic index backend switch: memory is
// the default, file needs a path, and a typo fails at startup instead of at the
// first findSimilar.
func TestVectorStoreSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.VectorStore != "memory" {
		t.Fatalf("VECTOR_STORE default = %q, want memory", cfg.VectorStore)
	}
	if cfg.VectorPath != "" {
		t.Fatalf("VECTOR_PATH default = %q, want empty", cfg.VectorPath)
	}

	path := filepath.Join(t.TempDir(), "semantic", "index.gob")
	cfg, err = LoadFrom(envMap(map[string]string{
		"VECTOR_STORE": "file",
		"VECTOR_PATH":  path,
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.VectorStore != "file" || cfg.VectorPath != path {
		t.Fatalf("vector settings = %q / %q", cfg.VectorStore, cfg.VectorPath)
	}
	// The value is case-insensitive like every other backend switch.
	cfg, err = LoadFrom(envMap(map[string]string{"VECTOR_STORE": "FILE", "VECTOR_PATH": path}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.VectorStore != "file" {
		t.Fatalf("VECTOR_STORE = %q, want the lowercased value", cfg.VectorStore)
	}
	// A stray path with the memory backend is ignored, not an error: an operator
	// switching back should not have to unset everything.
	if _, err := LoadFrom(envMap(map[string]string{"VECTOR_PATH": path})); err != nil {
		t.Fatalf("VECTOR_PATH with VECTOR_STORE=memory was rejected: %v", err)
	}
}

func TestVectorStoreRejectsInvalidValues(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"unknown backend": {
			env:  map[string]string{"VECTOR_STORE": "pgvector"},
			want: "VECTOR_STORE",
		},
		"file without path": {
			env:  map[string]string{"VECTOR_STORE": "file"},
			want: "VECTOR_PATH",
		},
		"file with a directory": {
			env:  map[string]string{"VECTOR_STORE": "file", "VECTOR_PATH": dir},
			want: "VECTOR_PATH",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadFrom(envMap(tc.env))
			if err == nil {
				t.Fatalf("expected an error for %v", tc.env)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %s", err, tc.want)
			}
		})
	}
}

func TestRedactedReportsVectorStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.gob")
	cfg, err := LoadFrom(envMap(map[string]string{
		"VECTOR_STORE":      "file",
		"VECTOR_PATH":       path,
		"SEMANTIC_MAX_DOCS": "250",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	red := cfg.Redacted()
	if got, _ := red["vector_store"].(string); got != "file" {
		t.Fatalf("redacted vector_store = %q, want file", got)
	}
	if got, _ := red["vector_path"].(string); got != path {
		t.Fatalf("redacted vector_path = %q, want %q", got, path)
	}
	if got, _ := red["vector_max_docs"].(int); got != 250 {
		t.Fatalf("redacted vector_max_docs = %v, want 250", red["vector_max_docs"])
	}
}
