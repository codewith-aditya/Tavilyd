// Package vector is the in-process vector index behind the Exa facade's
// semantic layer.
//
// MemoryStore is deliberately per replica and in memory. Cross-replica
// persistence is out of scope for P0: the index is a cache of pages this
// process has fetched, it disappears on restart, and a findSimilar call served
// by a sibling replica that has not fetched the URL answers "not indexed yet".
// Store is the seam that hides this: P1 can swap in pgvector, Redis or Qdrant
// behind the same four methods without touching the handlers.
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
	mu      sync.Mutex
	entries map[string]entry
	maxDocs int
	ttl     time.Duration
	now     func() time.Time
	seq     uint64
}

type entry struct {
	vec     []float32
	meta    map[string]string
	expires time.Time
	seq     uint64
}

// NewMemoryStore builds an empty store. MaxDocs and TTL must be positive;
// callers that pass nonsense get a working store with the defaults rather than
// an index that silently stores nothing.
func NewMemoryStore(cfg Config) *MemoryStore {
	maxDocs := cfg.MaxDocs
	if maxDocs < 1 {
		maxDocs = 5000
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &MemoryStore{
		entries: make(map[string]entry, min(maxDocs, 1024)),
		maxDocs: maxDocs,
		ttl:     ttl,
		now:     now,
	}
}

// Put implements Store. The vector is L2-normalized on write so Search is a dot
// product, and both slices and maps are copied so a caller cannot mutate an
// indexed entry afterwards.
func (s *MemoryStore) Put(ctx context.Context, id string, vec []float32, meta map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(vec) == 0 {
		return fmt.Errorf("%w: %s", ErrEmptyVector, id)
	}
	if id == "" {
		return errors.New("vector: empty id")
	}
	stored := Normalize(append([]float32(nil), vec...))
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.purgeLocked(now)
	if _, exists := s.entries[id]; !exists {
		s.evictLocked(1)
	}
	s.seq++
	s.entries[id] = entry{
		vec:     stored,
		meta:    copyMeta(meta),
		expires: now.Add(s.ttl),
		seq:     s.seq,
	}
	return nil
}

// Get implements Store.
func (s *MemoryStore) Get(ctx context.Context, id string) ([]float32, map[string]string, bool) {
	if ctx.Err() != nil {
		return nil, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok {
		return nil, nil, false
	}
	if !s.now().Before(e.expires) {
		delete(s.entries, id)
		return nil, nil, false
	}
	return append([]float32(nil), e.vec...), copyMeta(e.meta), true
}

// Search implements Store: an exact cosine scan. Results are ordered by score
// descending with a deterministic id tie-break, so two runs over the same index
// return the same order.
func (s *MemoryStore) Search(ctx context.Context, vec []float32, k int) ([]Hit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k <= 0 || len(vec) == 0 {
		return []Hit{}, nil
	}
	s.mu.Lock()
	s.purgeLocked(s.now())
	hits := make([]Hit, 0, len(s.entries))
	for id, e := range s.entries {
		score := Cosine(vec, e.vec)
		// Drop non-positive neighbours: an orthogonal or opposite vector is not
		// a neighbour, and returning it would invent similarity that is not
		// there.
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{ID: id, Score: score, Meta: copyMeta(e.meta)})
	}
	s.mu.Unlock()

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

// Len implements Store and reports live entries only.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeLocked(s.now())
	return len(s.entries)
}

// purgeLocked drops expired entries. Eviction is lazy - on the operations that
// touch the map - so the store needs no janitor goroutine and a test never has
// to stop one.
func (s *MemoryStore) purgeLocked(now time.Time) {
	for id, e := range s.entries {
		if !now.Before(e.expires) {
			delete(s.entries, id)
		}
	}
}

// evictLocked makes room for n new entries by dropping the ones closest to
// expiry first (that is: the oldest writes), with seq and id as tie-breaks. The
// ordering is total, so eviction is reproducible.
func (s *MemoryStore) evictLocked(n int) {
	for len(s.entries)+n > s.maxDocs && len(s.entries) > 0 {
		victim := ""
		var victimEntry entry
		for id, e := range s.entries {
			if victim == "" || evictsBefore(id, e, victim, victimEntry) {
				victim, victimEntry = id, e
			}
		}
		delete(s.entries, victim)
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
