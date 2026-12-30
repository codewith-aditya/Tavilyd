package vector

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNoPath is returned by NewFileStore when Options.Path is empty. A file
// store with no file would silently be a memory store, which is exactly the
// surprise the backend exists to avoid.
var ErrNoPath = errors.New("vector: FileStore requires a path")

const (
	// fileStoreVersion is written into every snapshot. A future layout change
	// bumps it, and an older process reads the mismatch as "start empty" instead
	// of decoding one format into the other.
	fileStoreVersion = 1

	// snapshotBufBytes sizes the buffered writer and reader. A snapshot of a few
	// thousand vectors is tens of MB, so the default 4 KiB buffer means a lot of
	// write syscalls.
	snapshotBufBytes = 1 << 16
)

// Options configures a FileStore.
type Options struct {
	// Path is the gob file. It is required; the parent directory is created when
	// missing so a fresh volume works without a manual mkdir.
	Path string
	// MaxDocs bounds the index; past it the entry closest to expiry is evicted.
	// A value loaded from disk that no longer fits is trimmed the same way.
	MaxDocs int
	// TTL is how long an entry stays searchable. Expiry is wall-clock time, so a
	// snapshot loaded after a restart keeps counting from the original write.
	TTL time.Duration
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
	// Log receives load and write warnings; nil means slog.Default().
	Log *slog.Logger
}

// FileStore is a Store that persists the index to a gob file.
//
// Every Put rewrites the whole snapshot through a temporary file and a rename.
// That is deliberately synchronous: the point of the backend is that a page
// indexed a second ago is still indexed after a crash, and a snapshot that is
// only flushed later is a snapshot that is missing exactly when it matters. The
// cost is bounded by SEMANTIC_MAX_DOCS (a full 5000-document index of
// 1536-dimension vectors is roughly 30 MB), and indexing already pays for an
// embeddings round trip, so operators who need cheaper writes should keep
// VECTOR_STORE=memory.
//
// Like MemoryStore it is bounded, TTL-scoped and safe for concurrent use.
type FileStore struct {
	path string
	log  *slog.Logger
	// mu guards col and every disk write: the snapshot has to be taken from the
	// same state the write reports success for.
	mu  sync.Mutex
	col *collection
}

// fileSnapshot is the on-disk shape. The version field is checked on load; the
// entries keep their expiry and sequence so a restart preserves both the TTL and
// the eviction order.
type fileSnapshot struct {
	Version int
	Entries []fileEntry
}

type fileEntry struct {
	ID      string
	Vec     []float32
	Meta    map[string]string
	Expires time.Time
	Seq     uint64
}

// NewFileStore opens (or starts) the index at opts.Path. A missing file is a
// fresh index. A corrupt, unreadable or future-version file is a warning and a
// fresh index: the semantic index is a cache of pages this deployment fetched,
// and refusing to boot over a damaged cache would take the whole API down with
// it.
func NewFileStore(opts Options) (*FileStore, error) {
	path := strings.TrimSpace(opts.Path)
	if path == "" {
		return nil, fmt.Errorf("%w", ErrNoPath)
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil, fmt.Errorf("vector: index path %s is a directory", path)
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("vector: create index directory %s: %w", dir, err)
		}
	}
	s := &FileStore{
		path: path,
		log:  log,
		col:  newCollection(opts.MaxDocs, opts.TTL, opts.Now),
	}
	s.load()
	return s, nil
}

// Put implements Store. The entry is live in memory even when the snapshot write
// fails, so a read-only volume degrades durability instead of breaking
// findSimilar; the error is still returned so the caller can log it.
func (s *FileStore) Put(ctx context.Context, id string, vec []float32, meta map[string]string) error {
	if err := validatePut(ctx, id, vec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.col.put(id, vec, meta)
	// col.put also purges expired entries and evicts past MaxDocs, so one write
	// here covers Put and eviction together.
	return s.persistLocked()
}

// Get implements Store.
func (s *FileStore) Get(ctx context.Context, id string) ([]float32, map[string]string, bool) {
	if ctx.Err() != nil {
		return nil, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.col.get(id)
	if !ok {
		return nil, nil, false
	}
	return e.vec, e.meta, true
}

// Search implements Store.
func (s *FileStore) Search(ctx context.Context, vec []float32, k int) ([]Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.col.search(vec, k), nil
}

// Len implements Store and reports live entries only.
func (s *FileStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.col.liveLen()
}

// load restores the snapshot into the collection. Callers hold no lock yet: this
// runs from the constructor, before the store is shared.
func (s *FileStore) load() {
	f, err := os.Open(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		s.log.Warn("vector: cannot read index file, starting empty", "path", s.path, "error", err)
		return
	}
	defer func() { _ = f.Close() }()

	var snap fileSnapshot
	if err := gob.NewDecoder(bufio.NewReaderSize(f, snapshotBufBytes)).Decode(&snap); err != nil {
		s.log.Warn("vector: corrupt index file, starting empty", "path", s.path, "error", err)
		return
	}
	if snap.Version != fileStoreVersion {
		s.log.Warn("vector: unsupported index file version, starting empty",
			"path", s.path, "version", snap.Version, "want", fileStoreVersion)
		return
	}
	s.col.restore(snap.Entries)
}

// persistLocked writes the whole collection to a temporary file in the same
// directory, then renames it over the index. A reader therefore sees either the
// previous snapshot or the new one, never a half-written file - and a crash
// between write and rename leaves an orphan temp file, not a broken index.
func (s *FileStore) persistLocked() error {
	dir, base := filepath.Split(s.path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, base+".tmp-*")
	if err != nil {
		return fmt.Errorf("vector: write index %s: %w", s.path, err)
	}
	tmpName := tmp.Name()
	snap := fileSnapshot{Version: fileStoreVersion, Entries: s.col.snapshot()}

	w := bufio.NewWriterSize(tmp, snapshotBufBytes)
	err = gob.NewEncoder(w).Encode(snap)
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		// fsync before the rename: a snapshot that survives the rename but not
		// the crash would read as valid and be missing entries. Only the file is
		// synced, not the directory: a lost snapshot is an empty cache, a
		// half-written one is corruption, and only the second one matters.
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("vector: write index %s: %w", s.path, err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("vector: replace index %s: %w", s.path, err)
	}
	return nil
}

// snapshot copies live entries into the on-disk shape, oldest write first. The
// order is not needed to decode the file, but a stable byte order makes two
// snapshots of the same state comparable.
func (c *collection) snapshot() []fileEntry {
	c.purge(c.now())
	out := make([]fileEntry, 0, len(c.entries))
	for id, e := range c.entries {
		out = append(out, fileEntry{
			ID:      id,
			Vec:     append([]float32(nil), e.vec...),
			Meta:    copyMeta(e.meta),
			Expires: e.expires,
			Seq:     e.seq,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// restore seeds the collection from a snapshot. Entries that expired while the
// process was down are dropped, and a snapshot larger than the configured
// MaxDocs is trimmed with the normal eviction order: a lowered bound must shrink
// the index, not be ignored until the next restart.
func (c *collection) restore(entries []fileEntry) {
	now := c.now()
	for _, e := range entries {
		if e.ID == "" || len(e.Vec) == 0 {
			continue
		}
		if !now.Before(e.Expires) {
			continue
		}
		if e.Seq > c.seq {
			c.seq = e.Seq
		}
		c.entries[e.ID] = entry{
			vec:     Normalize(append([]float32(nil), e.Vec...)),
			meta:    copyMeta(e.Meta),
			expires: e.Expires,
			seq:     e.Seq,
		}
	}
	c.evict(0)
}
