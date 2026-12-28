package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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

// errSemanticDisabled is returned by helpers when SEMANTIC_ENABLED is off.
var errSemanticDisabled = errors.New("semantic layer disabled")

// semanticIndex is the per-replica semantic layer: an embedder, a vector store
// and a short-lived memory of which URLs are already embedded.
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
	return &semanticIndex{
		emb: emb, store: st, weight: weight, ttl: ttl, log: log, now: time.Now,
		recent: make(map[string]time.Time), recentCap: recentCap,
	}
}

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
	vecs, err := s.emb.Embed(embedCtx, []string{payload})
	if err != nil {
		s.log.Debug("semantic index: embed failed", "url", rawURL, "error", err)
		return
	}
	if len(vecs) != 1 || len(vecs[0]) == 0 {
		s.log.Debug("semantic index: embedder returned no usable vector", "url", rawURL)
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
	vecs, err := s.emb.Embed(ctx, inputs)
	if err != nil {
		return nil, err
	}
	if len(vecs) != len(inputs) {
		return nil, fmt.Errorf("semantic: embedder returned %d vectors for %d inputs", len(vecs), len(inputs))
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
	vecs, err := s.emb.Embed(ctx, []string{truncateRunes(strings.TrimSpace(query), semanticTextChars)})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 || len(vecs[0]) == 0 {
		return nil, fmt.Errorf("semantic: embedder returned %d vectors for the query", len(vecs))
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
