package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/embed"
	"github.com/astralabs/tavilyd/internal/extract"
	"github.com/astralabs/tavilyd/internal/search"
	"github.com/astralabs/tavilyd/internal/vector"
)

// semanticTextChars caps how much of a page is embedded. 8k characters cover
// the gist of a long article; past that, navigation and boilerplate dilute the
// vector more than the extra prose helps it.
const semanticTextChars = 8000

// semanticIndexTimeout bounds one embed-and-store round trip triggered by a
// page fetch. Indexing is an enhancement, so a slow embeddings endpoint costs a
// request milliseconds - not the endpoint's own timeout.
const semanticIndexTimeout = 3 * time.Second

// semanticEmbedCacheCap bounds the text-hash cache. One entry is one truncated
// page vector (~6 KB at 1536 dimensions), so 512 entries cost a few MB and still
// absorb the repeats that matter: the same article under two URLs, a query
// issued twice, a page re-indexed after its URL guard expired.
const semanticEmbedCacheCap = 512

// errSemanticDisabled is returned by helpers when SEMANTIC_ENABLED is off.
var errSemanticDisabled = errors.New("semantic layer disabled")

// semanticIndex is the per-replica semantic layer: an embedder, a vector store,
// a short-lived memory of which URLs are already embedded and a small cache of
// vectors by text hash so the same text is never embedded twice.
//
// It serves the Exa facade only. /search keeps its cross-encoder ranking
// untouched, so nothing here can move a Tavily result.
type semanticIndex struct {
	emb    embed.Embedder
	store  vector.Store
	weight float64
	ttl    time.Duration
	log    *slog.Logger
	now    func() time.Time

	// dim is the vector width the first successful response defined. It is
	// latched, not re-read from the embedder, so a model swap mid-flight cannot
	// mix widths in one index: cosine compares the overlapping prefix, which
	// would quietly make every short vector look like a neighbour.
	dim atomic.Int64
	// cache remembers vectors by text hash so the same text is embedded once.
	cache *embedCache

	// recent keys (store ids) that were embedded within ttl, so a page fetched
	// twice in one request batch - or by backfill - is embedded once.
	mu        sync.Mutex
	recent    map[string]time.Time
	recentCap int
}

func newSemanticIndex(cfg *config.Config, emb embed.Embedder, st vector.Store, log *slog.Logger) *semanticIndex {
	if cfg == nil || emb == nil || st == nil {
		return nil
	}
	weight := cfg.SemanticWeight
	switch {
	case weight < 0:
		weight = 0
	case weight > 1:
		weight = 1
	}
	ttl := cfg.SemanticIndexTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	recentCap := cfg.SemanticMaxDocs
	if recentCap < 64 {
		recentCap = 64
	}
	s := &semanticIndex{
		emb: emb, store: st, weight: weight, ttl: ttl, log: log, now: time.Now,
		recent: make(map[string]time.Time), recentCap: recentCap,
	}
	// A local embedder knows its width before the first call; latching it here
	// means even the first remote vector that disagrees is refused instead of
	// stored next to incompatible neighbours.
	if d := emb.Dim(); d > 0 {
		s.dim.Store(int64(d))
	}
	s.cache = newEmbedCache(semanticEmbedCacheCap, ttl, s.clock)
	return s
}

// clock is the one time source of the index. The embed cache reads through it so
// an injected clock (tests, TTL refresh) moves both the URL guard and the cache.
func (s *semanticIndex) clock() time.Time { return s.now() }

// semanticDocID builds the index key for a page. Canonicalizing first means the
// same article reached through tracking parameters, a fragment or a "www."
// alias maps onto one entry instead of three.
func semanticDocID(rawURL string) (string, bool) {
	canonical, err := search.Canonical(rawURL)
	if err != nil || canonical == "" {
		return "", false
	}
	return "url:" + canonical, true
}

// checkDim latches the vector width from the first response and rejects anything
// that disagrees. Cosine compares the overlapping prefix of two vectors, so a
// 1536-dimension query scored against 256-dimension pages would look similar to
// everything in the index: a silent wrong answer rather than a visible failure,
// which is why the width is enforced here and not left to the embedder.
func (s *semanticIndex) checkDim(vecs [][]float32) error {
	width := 0
	for _, v := range vecs {
		switch {
		case len(v) == 0:
			continue
		case width == 0:
			width = len(v)
		case len(v) != width:
			return fmt.Errorf("semantic: embedder returned mixed vector widths %d and %d in one response; check EMBEDDINGS_MODEL", width, len(v))
		}
	}
	if width == 0 {
		return nil
	}
	for {
		switch known := int(s.dim.Load()); {
		case known == 0:
			if s.dim.CompareAndSwap(0, int64(width)) {
				return nil
			}
		case known == width:
			return nil
		default:
			return fmt.Errorf("semantic: embedder returned %d-dimension vectors but the first response defined %d; a different EMBEDDINGS_MODEL needs a fresh index (move VECTOR_PATH aside or restart with VECTOR_STORE=memory)", width, known)
		}
	}
}

// embed resolves texts to vectors, asking the embedder only for the texts the
// cache does not already know. Everything it returns is non-empty and shares the
// latched width, so callers can index or compare without re-checking.
//
// Batching stays the embedder's job (the HTTP client sends 32 inputs per
// request), but de-duplicating in the same batch matters: a query and the
// candidate that quotes it word for word used to be two billable inputs.
func (s *semanticIndex) embed(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	keys := make([][sha256.Size]byte, len(texts))
	missing := make([]string, 0, len(texts))
	missingKeys := make([][sha256.Size]byte, 0, len(texts))
	pending := make(map[[sha256.Size]byte]struct{}, len(texts))

	for i, text := range texts {
		key := sha256.Sum256([]byte(text))
		keys[i] = key
		if vec, ok := s.cache.get(key); ok {
			out[i] = vec
			continue
		}
		if _, dup := pending[key]; dup {
			continue
		}
		pending[key] = struct{}{}
		missing = append(missing, text)
		missingKeys = append(missingKeys, key)
	}
	if len(missing) == 0 {
		return out, nil
	}

	vecs, err := s.emb.Embed(ctx, missing)
	if err != nil {
		return nil, err
	}
	if len(vecs) != len(missing) {
		return nil, fmt.Errorf("semantic: embedder returned %d vectors for %d inputs", len(vecs), len(missing))
	}
	if err := s.checkDim(vecs); err != nil {
		return nil, err
	}
	fresh := make(map[[sha256.Size]byte][]float32, len(missing))
	for i, vec := range vecs {
		if len(vec) == 0 {
			return nil, fmt.Errorf("semantic: embedder returned an empty vector for input %d", i)
		}
		s.cache.put(missingKeys[i], vec)
		fresh[missingKeys[i]] = vec
	}
	for i, key := range keys {
		if out[i] != nil {
			continue
		}
		vec, ok := fresh[key]
		if !ok {
			return nil, fmt.Errorf("semantic: no vector resolved for input %d", i)
		}
		out[i] = vec
	}
	return out, nil
}

// Index embeds one fetched page and stores it for /exa/findSimilar. It never
// returns an error: a page that fails to embed must not fail the extract that
// fetched it, so failures are logged and dropped.
func (s *semanticIndex) Index(ctx context.Context, rawURL, title, text string) {
	if s == nil {
		return
	}
	id, ok := semanticDocID(rawURL)
	if !ok {
		s.log.Debug("semantic index: skipping unparseable url", "url", rawURL)
		return
	}
	body := strings.TrimSpace(text)
	if body == "" {
		return
	}
	if s.fresh(id) {
		return
	}
	// The title is part of what gets embedded: a page titled "Kubernetes
	// probes" is about probes even when the body opens with release notes.
	payload := truncateRunes(strings.TrimSpace(title+"\n"+body), semanticTextChars)
	embedCtx, cancel := context.WithTimeout(ctx, semanticIndexTimeout)
	defer cancel()
	vecs, err := s.embed(embedCtx, []string{payload})
	if err != nil {
		s.log.Debug("semantic index: embed failed", "url", rawURL, "error", err)
		return
	}
	if err := s.store.Put(embedCtx, id, vecs[0], map[string]string{"url": rawURL, "title": title}); err != nil {
		s.log.Debug("semantic index: store rejected the vector", "url", rawURL, "error", err)
		return
	}
	s.markFresh(id)
}

// Similarity scores each text against query by cosine similarity of their
// embeddings. The query and the texts share one embedder call, which matters
// for HTTP embedders: one batch round trip instead of len(texts)+1.
func (s *semanticIndex) Similarity(ctx context.Context, query string, texts []string) ([]float64, error) {
	if s == nil {
		return nil, errSemanticDisabled
	}
	if len(texts) == 0 {
		return nil, nil
	}
	inputs := make([]string, 0, len(texts)+1)
	inputs = append(inputs, truncateRunes(strings.TrimSpace(query), semanticTextChars))
	for _, t := range texts {
		inputs = append(inputs, truncateRunes(strings.TrimSpace(t), semanticTextChars))
	}
	vecs, err := s.embed(ctx, inputs)
	if err != nil {
		return nil, err
	}
	out := make([]float64, len(texts))
	for i := range texts {
		out[i] = vector.Cosine(vecs[0], vecs[i+1])
	}
	return out, nil
}

// SimilarToURL returns the neighbours of an indexed page, most similar first.
// The boolean reports whether the URL is indexed at all: the handler answers
// 404 instead of inventing neighbours for a page we never embedded.
func (s *semanticIndex) SimilarToURL(ctx context.Context, rawURL string, k int) ([]vector.Hit, bool, error) {
	if s == nil {
		return nil, false, errSemanticDisabled
	}
	id, ok := semanticDocID(rawURL)
	if !ok {
		return nil, false, fmt.Errorf("invalid url: %s", rawURL)
	}
	vec, _, found := s.store.Get(ctx, id)
	if !found {
		return nil, false, nil
	}
	// Ask for one extra hit and drop the seed: a page is never its own
	// neighbour in the response.
	hits, err := s.store.Search(ctx, vec, k+1)
	if err != nil {
		return nil, true, err
	}
	out := make([]vector.Hit, 0, len(hits))
	for _, h := range hits {
		if h.ID == id {
			continue
		}
		out = append(out, h)
	}
	if len(out) > k {
		out = out[:k]
	}
	return out, true, nil
}

// SimilarToQuery returns the indexed pages closest to a free-text query.
func (s *semanticIndex) SimilarToQuery(ctx context.Context, query string, k int) ([]vector.Hit, error) {
	if s == nil {
		return nil, errSemanticDisabled
	}
	vecs, err := s.embed(ctx, []string{truncateRunes(strings.TrimSpace(query), semanticTextChars)})
	if err != nil {
		return nil, err
	}
	return s.store.Search(ctx, vecs[0], k)
}

// blendScore mixes a lexical/rerank score with a cosine similarity. Both live in
// [0,1], so the weight is a plain convex split: 0 keeps the old order, 1 ranks on
// embeddings alone, anything between is a hybrid.
func blendScore(lexical, semantic, weight float64) float64 {
	switch {
	case weight <= 0:
		return lexical
	case weight >= 1:
		return semantic
	default:
		return (1-weight)*lexical + weight*semantic
	}
}

// embedCache remembers vectors by text hash. The URL guard (recent) only covers
// one canonical URL; identical text also arrives under syndicated URLs, as the
// same query in consecutive requests, and as a page re-indexed after its guard
// expired. Hashing the text catches all three, and on an HTTP embedder every hit
// is one request and one round trip that nobody pays for.
//
// It is bounded and TTL-scoped like the index itself so a long-lived process
// cannot grow it without limit.
type embedCache struct {
	mu       sync.Mutex
	entries  map[[sha256.Size]byte]cachedVector
	capacity int
	ttl      time.Duration
	now      func() time.Time
}

type cachedVector struct {
	vec []float32
	at  time.Time
}

func newEmbedCache(capacity int, ttl time.Duration, now func() time.Time) *embedCache {
	if capacity < 1 {
		capacity = semanticEmbedCacheCap
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if now == nil {
		now = time.Now
	}
	return &embedCache{
		entries:  make(map[[sha256.Size]byte]cachedVector, min(capacity, 256)),
		capacity: capacity,
		ttl:      ttl,
		now:      now,
	}
}

// get returns a copy of the cached vector. Two callers must never share one
// backing array: a caller that scales or zeroes elements in place would poison
// every later hit.
func (c *embedCache) get(key [sha256.Size]byte) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if c.now().Sub(e.at) >= c.ttl {
		delete(c.entries, key)
		return nil, false
	}
	return append([]float32(nil), e.vec...), true
}

// put stores a copy of vec, dropping expired entries first and then the oldest
// writes, until the cache fits its bound again.
func (c *embedCache) put(key [sha256.Size]byte, vec []float32) {
	if len(vec) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.entries[key] = cachedVector{vec: append([]float32(nil), vec...), at: now}
	if len(c.entries) <= c.capacity {
		return
	}
	for k, e := range c.entries {
		if now.Sub(e.at) >= c.ttl {
			delete(c.entries, k)
		}
	}
	for len(c.entries) > c.capacity {
		var (
			oldest   [sha256.Size]byte
			oldestAt time.Time
			found    bool
		)
		for k, e := range c.entries {
			if !found || e.at.Before(oldestAt) {
				oldest, oldestAt, found = k, e.at, true
			}
		}
		if !found {
			return
		}
		delete(c.entries, oldest)
	}
}

// size is the number of live entries; the bound and the TTL are tested through
// it rather than through synchronised internals.
func (c *embedCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// fresh reports whether id was embedded within ttl.
func (s *semanticIndex) fresh(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.recent[id]
	if !ok {
		return false
	}
	if s.now().Sub(at) >= s.ttl {
		delete(s.recent, id)
		return false
	}
	return true
}

// markFresh records id as embedded now and keeps the map bounded: expired
// entries first, then the oldest writes, so a long-lived process cannot grow it
// without limit.
func (s *semanticIndex) markFresh(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.recent[id] = now
	if len(s.recent) <= s.recentCap {
		return
	}
	for key, at := range s.recent {
		if now.Sub(at) >= s.ttl {
			delete(s.recent, key)
		}
	}
	for len(s.recent) > s.recentCap {
		oldest, oldestAt := "", now
		for key, at := range s.recent {
			if oldest == "" || at.Before(oldestAt) {
				oldest, oldestAt = key, at
			}
		}
		delete(s.recent, oldest)
	}
}

// indexPage feeds one fetched page into the semantic index. It is called from
// /extract and /exa/contents only: /search must stay exactly as fast and as
// cheap as it was, and its ranking is not allowed to depend on this.
func (s *Server) indexPage(ctx context.Context, rawURL string, art *extract.Article) {
	if s.semantic == nil || art == nil {
		return
	}
	// Prefer the plain text: markdown syntax ("**", "](http") is noise to an
	// embedder, and the cleaned text is what the page is actually about.
	text := strings.TrimSpace(art.Text)
	if text == "" {
		text = art.Markdown
	}
	s.semantic.Index(ctx, rawURL, art.Title, text)
}
