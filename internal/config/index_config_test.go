package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIndexSettings(t *testing.T) {
	cfg, err := LoadFrom(envMap(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.IndexEnabled {
		t.Fatal("INDEX_ENABLED must default to off: the index is an opt-in corpus")
	}
	if cfg.IndexPath != "" {
		t.Fatalf("INDEX_PATH default = %q, want empty", cfg.IndexPath)
	}
	if cfg.IndexMaxPages != 50000 {
		t.Fatalf("INDEX_MAX_PAGES default = %d, want 50000", cfg.IndexMaxPages)
	}

	path := filepath.Join(t.TempDir(), "corpus.gob")
	cfg, err = LoadFrom(envMap(map[string]string{
		"INDEX_ENABLED":   "on",
		"INDEX_PATH":      path,
		"INDEX_MAX_PAGES": "250",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.IndexEnabled || cfg.IndexPath != path || cfg.IndexMaxPages != 250 {
		t.Fatalf("index overrides = enabled %v, path %q, max %d",
			cfg.IndexEnabled, cfg.IndexPath, cfg.IndexMaxPages)
	}

	red := cfg.Redacted()
	if enabled, _ := red["index_enabled"].(bool); !enabled {
		t.Fatalf("Redacted()[index_enabled] = %v, want true", red["index_enabled"])
	}
	if got, _ := red["index_path"].(string); got != path {
		t.Fatalf("Redacted()[index_path] = %q, want %q", got, path)
	}
	if got, _ := red["index_max_pages"].(int); got != 250 {
		t.Fatalf("Redacted()[index_max_pages] = %v, want 250", red["index_max_pages"])
	}
}

func TestIndexSettingsRejectInvalidValues(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"enabled without a path": {
			env:  map[string]string{"INDEX_ENABLED": "on"},
			want: "INDEX_PATH is required when INDEX_ENABLED=on",
		},
		"pages below the floor": {
			env:  map[string]string{"INDEX_MAX_PAGES": "99"},
			want: "INDEX_MAX_PAGES must be between 100 and 1000000",
		},
		"pages above the ceiling": {
			env:  map[string]string{"INDEX_MAX_PAGES": "1000001"},
			want: "INDEX_MAX_PAGES must be between 100 and 1000000",
		},
		"bad onoff": {
			env:  map[string]string{"INDEX_ENABLED": "maybe"},
			want: "INDEX_ENABLED",
		},
		"missing directory": {
			env: map[string]string{
				"INDEX_ENABLED": "on",
				"INDEX_PATH":    filepath.Join(t.TempDir(), "missing", "corpus.gob"),
			},
			want: "INDEX_PATH directory",
		},
		"path is a directory": {
			env:  map[string]string{"INDEX_ENABLED": "on", "INDEX_PATH": t.TempDir()},
			want: "INDEX_PATH must be a file, not a directory",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadFrom(envMap(tc.env))
			if err == nil {
				t.Fatalf("expected an error for %v", tc.env)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}

	// A path left in the environment while the feature is off must not stop the
	// server: the value is unused, so it is not checked.
	if _, err := LoadFrom(envMap(map[string]string{
		"INDEX_PATH": filepath.Join(t.TempDir(), "missing", "corpus.gob"),
	})); err != nil {
		t.Fatalf("INDEX_PATH must not be validated when INDEX_ENABLED=off: %v", err)
	}

	// A path in a writable directory that does not exist yet is valid: the file
	// is created by the first seed, not at startup.
	if _, err := LoadFrom(envMap(map[string]string{
		"INDEX_ENABLED": "on",
		"INDEX_PATH":    filepath.Join(t.TempDir(), "not-created-yet.gob"),
	})); err != nil {
		t.Fatalf("a not-yet-created index file must be valid: %v", err)
	}
}
