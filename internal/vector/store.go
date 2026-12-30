// Package vector is the in-process vector index behind the Exa facade's
// semantic layer.
//
// Two stores implement Store. MemoryStore keeps the index in this process's
// memory; FileStore writes the same index to a gob file so a restart does not
// empty it. Both own one collection, which is where TTL expiry, the MaxDocs
// bound and the exact cosine scan live: choosing a backend changes where the
// index lives and nothing about how it behaves.
//
// Store is also the seam for a shared backend. pgvector, Redis or Qdrant can
// implement these four methods without touching the handlers, which is what
// would make findSimilar answer across replicas instead of per replica.
package vector

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// ErrEmptyVector is returned by Put when asked to store a vector with no
// dimensions: it can never be compared with anything.
var ErrEmptyVector = errors.New("vector: empty vector")

// ErrEmptyID is returned by Put when the key is empty: an entry nobody can
// address is garbage that still counts against MaxDocs.
var ErrEmptyID = errors.New("vector: empty id")

const (
	// defaultMaxDocs and defaultTTL keep a zero-valued Config or Options
	// working. An index that silently stores nothing is worse than a bounded
	// one, so a non-positive value means "use the default", never "store
	// nothing".
	defaultMaxDocs = 5000
	defaultTTL     = 24 * time.Hour
)

// Hit is one search result, most similar first.
type Hit struct {
	// ID is the key the vector was stored under, including its namespace
	// prefix ("url:<canonical>").
	ID string
	// Score is the cosine similarity in [-1, 1]; higher is more similar.
	Score float64
	// Meta is a copy of the metadata stored with the vector.
	Meta map[string]string
}

// Store is the vector index surface the API layer needs.
type Store interface {
	// Put stores vec under id, replacing any previous entry and metadata.
	Put(ctx context.Context, id string, vec []float32, meta map[string]string) error
	// Get returns the stored vector and metadata, false when id is absent or
	// expired.
	Get(ctx context.Context, id string) ([]float32, map[string]string, bool)
	// Search returns up to k nearest entries by cosine similarity.
	Search(ctx context.Context, vec []float32, k int) ([]Hit, error)
	// Len is the number of live entries.
	Len() int
}

// Config configures a MemoryStore.
type Config struct {
	// MaxDocs bounds the index; past it the entry closest to expiry is evicted.
	MaxDocs int
	// TTL is how long an entry stays searchable.
	TTL time.Duration
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
}

// MemoryStore is a bounded, TTL-scoped, mutex-protected vector index. It is
// small on purpose: an exact cosine scan over a few thousand documents costs
// microseconds and needs no dependency, no service and no migration.
type MemoryStore struct {
	mu  sync.Mutex
	col *collection
}

// NewMemoryStore builds an empty store. A non-positive MaxDocs or TTL falls back
// to the defaults rather than producing an index that stores nothing.
func NewMemoryStore(cfg Config) *MemoryStore {
	return &MemoryStore{col: newCollection(cfg.MaxDocs, cfg.TTL, cfg.Now)}
}

// Put implements Store. The vector is L2-normalized on write so Search is a dot
// product, and both slices and maps are copied so a caller cannot mutate an
// indexed entry afterwards.
func (s *MemoryStore) Put(ctx context.Context, id string, vec []float32, meta map[string]string) error {
	if err := validatePut(ctx, id, vec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.col.put(id, vec, meta)
	return nil
}

// Get implements Store.
func (s *MemoryStore) Get(ctx context.Context, id string) ([]float32, map[string]string, bool) {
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
func (s *MemoryStore) Search(ctx context.Context, vec []float32, k int) ([]Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.col.search(vec, k), nil
}

// Len implements Store and reports live entries only.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.col.liveLen()
}

// validatePut is the input check both stores apply before touching their state:
// a cancelled request, an empty id or an empty vector must never reach the
// index.
func validatePut(ctx context.Context, id string, vec []float32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(vec) == 0 {
		return fmt.Errorf("%w: %s", ErrEmptyVector, id)
	}
	if id == "" {
		return ErrEmptyID
	}
	return nil
}

// entry is one indexed document. FileStore persists exactly this shape, so the
// snapshot and the live index cannot disagree about what an entry is.
type entry struct {
	vec     []float32
	meta    map[string]string
	expires time.Time
	seq     uint64
}

// collection is the index itself: TTL purge, bounded eviction and one exact
// cosine scan. Both stores use it so ranking, expiry and eviction have a single
// implementation instead of two that can drift.
//
// It carries no lock of its own. Each store serializes access with its own
// mutex, because FileStore has to write the snapshot while holding the same
// lock that guards the entries.
type collection struct {
	entries map[string]entry
	maxDocs int
	ttl     time.Duration
	now     func() time.Time
	seq     uint64
}

func newCollection(maxDocs int, ttl time.Duration, now func() time.Time) *collection {
	if maxDocs < 1 {
		maxDocs = defaultMaxDocs
	}
	if ttl <= 0 {
		ttl = defaultTTL
	}
	if now == nil {
		now = time.Now
	}
	return &collection{
		entries: make(map[string]entry, min(maxDocs, 1024)),
		maxDocs: maxDocs,
		ttl:     ttl,
		now:     now,
	}
}

// put stores a validated vector, replacing any previous entry. It normalizes on
// write so Search is a dot product, and copies both inputs so a caller cannot
// mutate an indexed entry afterwards.
func (c *collection) put(id string, vec []float32, meta map[string]string) {
	now := c.now()
	c.purge(now)
	if _, exists := c.entries[id]; !exists {
		c.evict(1)
	}
	c.seq++
	c.entries[id] = entry{
		vec:     Normalize(append([]float32(nil), vec...)),
		meta:    copyMeta(meta),
		expires: now.Add(c.ttl),
		seq:     c.seq,
	}
}

// get returns a copy of the entry, dropping it first when it has expired.
func (c *collection) get(id string) (entry, bool) {
	e, ok := c.entries[id]
	if !ok {
		return entry{}, false
	}
	if !c.now().Before(e.expires) {
		delete(c.entries, id)
		return entry{}, false
	}
	return entry{
		vec:     append([]float32(nil), e.vec...),
		meta:    copyMeta(e.meta),
		expires: e.expires,
		seq:     e.seq,
	}, true
}

// search runs one exact cosine scan. Results are ordered by score descending
// with a deterministic id tie-break, so two runs over the same index return the
// same order.
func (c *collection) search(vec []float32, k int) []Hit {
	if k <= 0 || len(vec) == 0 {
		return []Hit{}
	}
	c.purge(c.now())
	hits := make([]Hit, 0, len(c.entries))
	for id, e := range c.entries {
		score := Cosine(vec, e.vec)
		// Drop non-positive neighbours: an orthogonal or opposite vector is not
		// a neighbour, and returning it would invent similarity that is not
		// there.
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{ID: id, Score: score, Meta: copyMeta(e.meta)})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// liveLen reports live entries only.
func (c *collection) liveLen() int {
	c.purge(c.now())
	return len(c.entries)
}

// purge drops expired entries. Eviction is lazy - on the operations that touch
// the map - so the store needs no janitor goroutine and a test never has to stop
// one.
func (c *collection) purge(now time.Time) {
	for id, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, id)
		}
	}
}

// evict makes room for n new entries by dropping the ones closest to expiry
// first (that is: the oldest writes), with seq and id as tie-breaks. The
// ordering is total, so eviction is reproducible.
func (c *collection) evict(n int) {
	for len(c.entries)+n > c.maxDocs && len(c.entries) > 0 {
		victim := ""
		var victimEntry entry
		for id, e := range c.entries {
			if victim == "" || evictsBefore(id, e, victim, victimEntry) {
				victim, victimEntry = id, e
			}
		}
		delete(c.entries, victim)
	}
}

// evictsBefore orders two entries for eviction: earlier expiry first, then the
// older write, then the smaller id. The order is total so eviction is
// reproducible instead of map-iteration dependent.
func evictsBefore(id string, e entry, victimID string, victim entry) bool {
	switch {
	case !e.expires.Equal(victim.expires):
		return e.expires.Before(victim.expires)
	case e.seq != victim.seq:
		return e.seq < victim.seq
	default:
		return id < victimID
	}
}

// Cosine returns the cosine similarity of a and b, comparing the overlapping
// prefix when the widths differ. A zero vector has no direction and scores 0
// instead of NaN.
//
// Comparing a prefix is why the API layer latches the embedder's width: a
// 1536-dimension query scored against a 256-dimension page would look
// suspiciously similar to everything.
func Cosine(a, b []float32) float64 {
	n := min(len(a), len(b))
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// Normalize returns vec scaled to unit length. A zero vector is returned
// unchanged.
func Normalize(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return vec
	}
	inv := 1 / math.Sqrt(sum)
	for i := range vec {
		vec[i] = float32(float64(vec[i]) * inv)
	}
	return vec
}

func copyMeta(meta map[string]string) map[string]string {
	if meta == nil {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}
