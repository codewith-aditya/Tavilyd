package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/vector"
)

// TestBuildVectorStoreChoosesBackend pins the wiring between VECTOR_STORE and
// the store the API receives, including the part that actually matters: a file
// store built a second time (a restart) still knows the pages the first one
// indexed.
func TestBuildVectorStoreChoosesBackend(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()

	memoryCfg := &config.Config{VectorStore: "memory", SemanticMaxDocs: 10, SemanticIndexTTL: time.Hour}
	store, err := buildVectorStore(memoryCfg, log)
	if err != nil {
		t.Fatalf("memory store: %v", err)
	}
	if _, ok := store.(*vector.MemoryStore); !ok {
		t.Fatalf("VECTOR_STORE=memory built a %T", store)
	}

	path := filepath.Join(t.TempDir(), "semantic", "index.gob")
	fileCfg := &config.Config{VectorStore: "file", VectorPath: path, SemanticMaxDocs: 10, SemanticIndexTTL: time.Hour}
	first, err := buildVectorStore(fileCfg, log)
	if err != nil {
		t.Fatalf("file store: %v", err)
	}
	if _, ok := first.(*vector.FileStore); !ok {
		t.Fatalf("VECTOR_STORE=file built a %T", first)
	}
	if err := first.Put(ctx, "url:https://example.test/page", []float32{1, 0},
		map[string]string{"url": "https://example.test/page", "title": "Page"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("index file not written: %v", err)
	}

	// Second build over the same config stands in for a process restart.
	second, err := buildVectorStore(fileCfg, log)
	if err != nil {
		t.Fatalf("file store after restart: %v", err)
	}
	if second.Len() != 1 {
		t.Fatalf("reopened store Len() = %d, want 1: the index did not survive", second.Len())
	}
	vec, meta, found := second.Get(ctx, "url:https://example.test/page")
	if !found || len(vec) == 0 || meta["title"] != "Page" {
		t.Fatalf("entry lost across the restart: vec=%v meta=%v found=%v", vec, meta, found)
	}
	hits, err := second.Search(ctx, []float32{1, 0}, 5)
	if err != nil {
		t.Fatalf("Search after restart: %v", err)
	}
	if len(hits) != 1 || hits[0].Meta["url"] != "https://example.test/page" {
		t.Fatalf("search after restart = %+v", hits)
	}

	// A path that cannot hold a file fails startup loudly instead of silently
	// degrading to memory.
	badCfg := &config.Config{VectorStore: "file", VectorPath: t.TempDir(), SemanticMaxDocs: 10, SemanticIndexTTL: time.Hour}
	if _, err := buildVectorStore(badCfg, log); err == nil {
		t.Fatal("a directory was accepted as VECTOR_PATH")
	}
}
