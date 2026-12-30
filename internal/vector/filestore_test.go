package vector

import (
	"context"
	"encoding/gob"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestFileStore(t *testing.T, path string, maxDocs int, ttl time.Duration, clk *fakeClock) *FileStore {
	t.Helper()
	opts := Options{Path: path, MaxDocs: maxDocs, TTL: ttl, Log: testLogger()}
	if clk != nil {
		opts.Now = clk.now
	}
	s, err := NewFileStore(opts)
	if err != nil {
		t.Fatalf("NewFileStore(%s): %v", path, err)
	}
	return s
}

// TestFileStoreRoundTripAcrossNew is the whole promise of the backend: an entry
// written by one process is readable by the next one, without the API layer
// knowing which store it got.
func TestFileStoreRoundTripAcrossNew(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "index.gob")
	clk := &fakeClock{t: time.Unix(1700000000, 0)}

	first := newTestFileStore(t, path, 10, time.Hour, clk)
	if first.Len() != 0 {
		t.Fatalf("fresh store Len() = %d", first.Len())
	}
	meta := map[string]string{"url": "https://a.test/post", "title": "A"}
	if err := first.Put(ctx, "url:https://a.test/post", []float32{3, 0, 0}, meta); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := first.Put(ctx, "url:https://b.test/post", []float32{0.6, 0.8, 0}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	before, err := first.Search(ctx, []float32{1, 0, 0}, 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	// A second store over the same path stands in for a process restart. The
	// clock does not move, so nothing may have expired in between.
	second := newTestFileStore(t, path, 10, time.Hour, clk)
	if second.Len() != 2 {
		t.Fatalf("reopened Len() = %d, want 2", second.Len())
	}
	vec, gotMeta, ok := second.Get(ctx, "url:https://a.test/post")
	if !ok {
		t.Fatal("reopened store lost the entry")
	}
	// Put normalizes, and the snapshot round-trips the normalized vector.
	if math.Abs(float64(vec[0])-1) > 1e-6 {
		t.Fatalf("vector not normalized after reload: %v", vec)
	}
	if gotMeta["title"] != "A" || gotMeta["url"] != "https://a.test/post" {
		t.Fatalf("meta lost in the snapshot: %v", gotMeta)
	}

	after, err := second.Search(ctx, []float32{1, 0, 0}, 10)
	if err != nil {
		t.Fatalf("Search after reopen: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("hits after reload = %d, want %d", len(after), len(before))
	}
	for i := range before {
		if after[i].ID != before[i].ID || math.Abs(after[i].Score-before[i].Score) > 1e-9 {
			t.Fatalf("hit %d changed across the restart: %+v vs %+v", i, before[i], after[i])
		}
		if after[i].Meta["url"] != before[i].Meta["url"] {
			t.Fatalf("meta changed across the restart: %+v vs %+v", before[i], after[i])
		}
	}

	// The rename is atomic, so a successful Put leaves the snapshot and no temp
	// file behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("atomic write left a temp file behind: %s", e.Name())
		}
	}
}

func TestFileStoreTTLExpiry(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "index.gob")
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestFileStore(t, path, 10, 50*time.Millisecond, clk)

	if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	clk.advance(49 * time.Millisecond)
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); !ok {
		t.Fatal("entry expired before its TTL")
	}
	clk.advance(2 * time.Millisecond)
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); ok {
		t.Fatal("entry outlived its TTL")
	}
	if s.Len() != 0 {
		t.Fatalf("Len() = %d after expiry", s.Len())
	}
	hits, err := s.Search(ctx, []float32{1, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("expired entry still searchable: %v", hits)
	}

	// A snapshot written now, reopened past its TTL, must not resurrect entries:
	// downtime is not a TTL extension.
	clk = &fakeClock{t: time.Unix(1700000000, 0)}
	live := newTestFileStore(t, path, 10, time.Hour, clk)
	if err := live.Put(ctx, "url:https://b.test/", []float32{1, 0}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	later := &fakeClock{t: clk.t.Add(2 * time.Hour)}
	reopened := newTestFileStore(t, path, 10, time.Hour, later)
	if reopened.Len() != 0 {
		t.Fatalf("reopened Len() = %d, want 0: an entry past its TTL must not come back", reopened.Len())
	}
	if _, _, ok := reopened.Get(ctx, "url:https://b.test/"); ok {
		t.Fatal("expired entry survived the reload")
	}
}

func TestFileStoreMaxDocs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.gob")
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestFileStore(t, path, 2, time.Hour, clk)
	ids := []string{"url:https://1.test/", "url:https://2.test/", "url:https://3.test/"}
	for _, id := range ids {
		if err := s.Put(ctx, id, []float32{1, 0}, nil); err != nil {
			t.Fatalf("Put(%s): %v", id, err)
		}
		clk.advance(time.Second)
	}
	if s.Len() != 2 {
		t.Fatalf("Len() = %d, want the bound 2", s.Len())
	}
	// The oldest write is the one that goes, both in memory and in the snapshot.
	if _, _, ok := s.Get(ctx, ids[0]); ok {
		t.Fatal("oldest entry survived eviction")
	}
	reopened := newTestFileStore(t, path, 2, time.Hour, clk)
	if reopened.Len() != 2 {
		t.Fatalf("reopened Len() = %d, want 2", reopened.Len())
	}
	if _, _, ok := reopened.Get(ctx, ids[0]); ok {
		t.Fatal("evicted entry came back from the snapshot")
	}

	// Lowering the bound between runs trims the loaded index instead of ignoring
	// the new setting until the next eviction.
	tightened := newTestFileStore(t, path, 1, time.Hour, clk)
	if tightened.Len() != 1 {
		t.Fatalf("Len() with MaxDocs=1 = %d", tightened.Len())
	}
	if _, _, ok := tightened.Get(ctx, ids[2]); !ok {
		t.Fatalf("the newest entry was not the one kept: %s", ids[2])
	}
	if err := tightened.Put(ctx, "url:https://4.test/", []float32{1, 0}, nil); err != nil {
		t.Fatalf("Put after trimming: %v", err)
	}
	if tightened.Len() != 1 {
		t.Fatalf("MaxDocs=1 not enforced after trim: Len() = %d", tightened.Len())
	}
}

func TestFileStoreCorruptFileStartsEmpty(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		write func(t *testing.T, path string)
	}{
		{
			name: "garbage bytes",
			write: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("not a gob snapshot"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "truncated gob",
			write: func(t *testing.T, path string) {
				t.Helper()
				valid := filepath.Join(t.TempDir(), "valid.gob")
				s := newTestFileStore(t, valid, 10, time.Hour, nil)
				if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(valid)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw[:len(raw)/2], 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unknown version",
			write: func(t *testing.T, path string) {
				t.Helper()
				f, err := os.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				snap := fileSnapshot{Version: fileStoreVersion + 1, Entries: []fileEntry{
					{ID: "url:https://a.test/", Vec: []float32{1, 0}, Expires: time.Now().Add(time.Hour)},
				}}
				if err := gob.NewEncoder(f).Encode(snap); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index.gob")
			tc.write(t, path)
			// A damaged cache is a warning, never a startup failure: the API has to
			// keep serving searches.
			s := newTestFileStore(t, path, 10, time.Hour, nil)
			if s.Len() != 0 {
				t.Fatalf("Len() = %d after a corrupt file, want 0", s.Len())
			}
			if err := s.Put(ctx, "url:https://b.test/", []float32{1, 0}, nil); err != nil {
				t.Fatalf("Put after a corrupt file: %v", err)
			}
			if _, _, ok := newTestFileStore(t, path, 10, time.Hour, nil).Get(ctx, "url:https://b.test/"); !ok {
				t.Fatal("the store did not overwrite the corrupt file with a valid snapshot")
			}
		})
	}
}

func TestFileStoreOptions(t *testing.T) {
	if _, err := NewFileStore(Options{}); !errors.Is(err, ErrNoPath) {
		t.Fatalf("empty path error = %v, want ErrNoPath", err)
	}
	dir := t.TempDir()
	if _, err := NewFileStore(Options{Path: dir}); err == nil {
		t.Fatal("a directory accepted as the index path")
	}
	// A missing parent directory is created, so a fresh volume needs no mkdir.
	path := filepath.Join(dir, "nested", "deeper", "index.gob")
	s := newTestFileStore(t, path, 10, time.Hour, nil)
	if err := s.Put(context.Background(), "url:https://a.test/", []float32{1}, nil); err != nil {
		t.Fatalf("Put under a created directory: %v", err)
	}
	// Zero MaxDocs/TTL must behave like the defaults, not like an index that
	// stores nothing.
	def := newTestFileStore(t, filepath.Join(dir, "def.gob"), 0, 0, nil)
	if err := def.Put(context.Background(), "url:https://a.test/", []float32{1}, nil); err != nil {
		t.Fatalf("default store Put: %v", err)
	}
	if def.Len() != 1 {
		t.Fatalf("default store Len() = %d", def.Len())
	}
	// The same input checks as MemoryStore.
	ctx := context.Background()
	if err := s.Put(ctx, "url:https://b.test/", nil, nil); !errors.Is(err, ErrEmptyVector) {
		t.Fatalf("empty vector error = %v, want ErrEmptyVector", err)
	}
	if err := s.Put(ctx, "", []float32{1}, nil); !errors.Is(err, ErrEmptyID) {
		t.Fatalf("empty id error = %v, want ErrEmptyID", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Put(cancelled, "url:https://c.test/", []float32{1}, nil); err == nil {
		t.Fatal("cancelled context accepted by Put")
	}
	if _, err := s.Search(cancelled, []float32{1}, 5); err == nil {
		t.Fatal("cancelled context accepted by Search")
	}
	hits, err := s.Search(ctx, nil, 5)
	if err != nil || len(hits) != 0 {
		t.Fatalf("Search(nil) = %v, %v", hits, err)
	}
}

// TestFileStoreWriteFailureKeepsMemoryEntry pins the degradation: a volume that
// went away must not take findSimilar with it, but the caller still learns that
// the write did not happen.
func TestFileStoreWriteFailureKeepsMemoryEntry(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "volume")
	path := filepath.Join(dir, "index.gob")
	s := newTestFileStore(t, path, 10, time.Hour, nil)
	if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Skipf("cannot remove the index directory on this platform: %v", err)
	}
	err := s.Put(ctx, "url:https://b.test/", []float32{0, 1}, nil)
	if err == nil {
		t.Fatal("Put reported success with an unwritable index path")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("write error does not name the path: %v", err)
	}
	// Both the old and the new entry are still served from memory.
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); !ok {
		t.Fatal("a failed snapshot write dropped a live entry")
	}
	if _, _, ok := s.Get(ctx, "url:https://b.test/"); !ok {
		t.Fatal("the vector that failed to persist was dropped from memory")
	}
}

func TestFileStoreConcurrentPutAndSearch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.gob")
	s := newTestFileStore(t, path, 200, time.Hour, nil)

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := "url:https://" + string(rune('a'+w)) + ".test/" + string(rune('a'+i%20))
				if err := s.Put(ctx, id, []float32{float32(i + 1), float32(w + 1)}, map[string]string{"url": id}); err != nil {
					t.Errorf("concurrent Put(%s): %v", id, err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := s.Search(ctx, []float32{1, 1}, 5); err != nil {
					t.Errorf("concurrent Search: %v", err)
					return
				}
				_ = s.Len()
				_, _, _ = s.Get(ctx, "url:https://a.test/a")
			}
		}()
	}
	wg.Wait()

	// The snapshot on disk has to match the live index after the storm.
	reopened := newTestFileStore(t, path, 200, time.Hour, nil)
	if reopened.Len() != s.Len() {
		t.Fatalf("snapshot Len() = %d, live Len() = %d", reopened.Len(), s.Len())
	}
	if reopened.Len() == 0 {
		t.Fatal("nothing was written")
	}
}

// TestFileStoreMatchesMemoryStore is the reason both stores own a collection:
// picking the backend must not change what a search returns.
func TestFileStoreMatchesMemoryStore(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	mem := newTestStore(10, time.Hour, clk)
	file := newTestFileStore(t, filepath.Join(t.TempDir(), "index.gob"), 10, time.Hour, clk)

	entries := []struct {
		id  string
		vec []float32
	}{
		{"url:https://exact.test/", []float32{1, 0, 0}},
		{"url:https://close.test/", []float32{0.9, 0.1, 0}},
		{"url:https://far.test/", []float32{0, 1, 0}},
		{"url:https://tie.test/", []float32{0.5, 0.5, 0}},
	}
	for _, e := range entries {
		if err := mem.Put(ctx, e.id, e.vec, map[string]string{"url": e.id}); err != nil {
			t.Fatal(err)
		}
		if err := file.Put(ctx, e.id, e.vec, map[string]string{"url": e.id}); err != nil {
			t.Fatal(err)
		}
	}
	queries := [][]float32{{1, 0, 0}, {0.5, 0.5, 0}, {0.2, 0.9, 0}, {1, 0}}
	for _, q := range queries {
		gotMem, err := mem.Search(ctx, q, 3)
		if err != nil {
			t.Fatal(err)
		}
		gotFile, err := file.Search(ctx, q, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotMem) != len(gotFile) {
			t.Fatalf("query %v: hits %d (memory) vs %d (file)", q, len(gotMem), len(gotFile))
		}
		for i := range gotMem {
			if gotMem[i].ID != gotFile[i].ID {
				t.Fatalf("query %v hit %d: id %q (memory) vs %q (file)", q, i, gotMem[i].ID, gotFile[i].ID)
			}
			if math.Abs(gotMem[i].Score-gotFile[i].Score) > 1e-12 {
				t.Fatalf("query %v hit %d: score %v (memory) vs %v (file)", q, i, gotMem[i].Score, gotFile[i].Score)
			}
		}
	}
}
