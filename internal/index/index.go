// Package index implements a small, local, full-text index: an in-memory
// inverted index with BM25 ranking and an optional gob file on disk.
//
// It exists so that repeated queries about pages an operator has already chose
// (a docs site, a wiki, a support corpus) can be answered without asking a
// third-party search engine. It is not a web index and it never crawls: a page
// is searchable only after Add.
//
// The whole index lives in one process. A second replica has its own copy, so
// the same seeding call has to reach every replica whose answers should include
// it.
package index

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/astralabs/tavilyd/internal/search"
)

// BM25 parameters. k1 controls how fast term frequency saturates, b how much a
// long document is penalised. 1.2/0.75 are the published defaults for short
// web-style documents, which is what this index stores.
const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// maxTextRunes caps what one document contributes to the index. Without it a
// single long page could hold the whole memory budget the operator sized with
// MaxDocs; 8k characters cover the gist of an article, and the rest of a page is
// navigation and boilerplate that mostly dilutes ranking.
const maxTextRunes = 8000

// defaultMaxDocs matches INDEX_MAX_PAGES so a caller that forgets MaxDocs still
// gets a bounded index.
const defaultMaxDocs = 50000

// Document is one indexed page.
type Document struct {
	URL       string
	Title     string
	Text      string
	Domain    string
	FetchedAt time.Time
	Hash      string
}

// Hit is one search result with its BM25 score. Scores are comparable within
// one response only: they are not probabilities and not Tavily's 0..1 scores.
type Hit struct {
	Document
	Score float64
}

// Stats describes the index. Bytes is an estimate of the heap it holds - the
// stored fields plus a fixed per-document and per-posting overhead - because an
// exact accounting would cost more than the answer is worth.
type Stats struct {
	Docs    int    `json:"docs"`
	Terms   int    `json:"terms"`
	Domains int    `json:"domains"`
	Bytes   int64  `json:"bytes"`
	Path    string `json:"path"`
}

// Options configures an Index.
//
// Path is the gob file that Save writes and New loads. An empty Path keeps the
// index in memory only, and Save becomes a no-op. MaxDocs bounds the number of
// stored documents; the oldest by FetchedAt is evicted first. Logger may be nil,
// in which case slog.Default is used: the only things logged are the corruption
// warnings that must not go unnoticed.
type Options struct {
	Path    string
	MaxDocs int
	Logger  *slog.Logger
}

// Index is a thread-safe BM25 index over the documents added to it.
type Index struct {
	mu       sync.RWMutex
	opts     Options
	log      *slog.Logger
	docs     map[string]*entry         // canonical URL -> document plus its term frequencies
	postings map[string]map[string]int // term -> canonical URL -> term frequency
	domains  map[string]int            // domain -> document count
	total    int                       // tokens across all documents, the BM25 length baseline
}

// entry is a document plus the numbers Search needs without re-tokenizing.
type entry struct {
	Document
	tf     map[string]int
	tokens int
}

// New builds an index and loads the file at opts.Path when it exists.
//
// A file that cannot be decoded is logged and ignored: a corrupt cache must not
// stop the server from starting, and the operator can re-seed. A Path that is a
// directory is a configuration mistake, so that one does fail.
func New(opts Options) (*Index, error) {
	if opts.MaxDocs < 0 {
		return nil, fmt.Errorf("index: MaxDocs must not be negative")
	}
	if opts.MaxDocs == 0 {
		opts.MaxDocs = defaultMaxDocs
	}
	if opts.Path != "" {
		opts.Path = cleanPath(opts.Path)
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	idx := &Index{
		opts:     opts,
		log:      opts.Logger,
		docs:     map[string]*entry{},
		postings: map[string]map[string]int{},
		domains:  map[string]int{},
	}
	if opts.Path == "" {
		return idx, nil
	}
	// A directory here is a configuration typo rather than corruption, and the
	// save would fail on it later, so it fails now with a message that names the
	// operand.
	if info, serr := os.Stat(opts.Path); serr == nil && info.IsDir() {
		return nil, fmt.Errorf("index: path %s is a directory", opts.Path)
	}
	docs, err := loadSnapshot(opts.Path)
	switch {
	case err != nil:
		idx.log.Warn("index file unreadable, starting empty", "path", opts.Path, "error", err)
	case len(docs) > 0:
		// Loading through the same path as Add keeps one definition of identity,
		// eviction and tokenization; a lowered MaxDocs also applies to old files.
		for _, doc := range docs {
			key, kerr := docKey(doc.URL)
			if kerr != nil {
				idx.log.Warn("index file holds an unusable url, skipping", "url", doc.URL, "error", kerr)
				continue
			}
			idx.putLocked(key, doc)
		}
		idx.evictLocked()
	}
	return idx, nil
}

// Add inserts or replaces documents. A document whose URL is already indexed is
// replaced, so re-seeding a page refreshes it instead of duplicating it.
//
// Domain and Hash are derived when empty, and Text is truncated to the stored
// limit; a caller only has to supply URL, Title, Text and FetchedAt. The call is
// all-or-nothing: an unusable document rejects the whole batch and leaves the
// index untouched, so a caller never has to work out which half landed.
func (i *Index) Add(docs ...Document) error {
	keys := make([]string, len(docs))
	for n, doc := range docs {
		key, err := docKey(doc.URL)
		if err != nil {
			return err
		}
		keys[n] = key
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	for n, doc := range docs {
		i.putLocked(keys[n], doc)
	}
	i.evictLocked()
	return nil
}

// Remove deletes the document for url, which may be any equivalent form of the
// indexed URL (a "www." alias, a trailing slash, tracking parameters). It
// reports whether a document was there.
func (i *Index) Remove(url string) bool {
	key, err := docKey(url)
	if err != nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.removeLocked(key)
}

// Search returns the best matches for query, best first, capped at limit. A
// query made only of stopwords, an empty index and limit <= 0 all answer with no
// hits: not matching is a normal answer, not an error.
func (i *Index) Search(query string, limit int) []Hit {
	if limit <= 0 {
		return nil
	}
	q := analyze(query)
	if len(q.tf) == 0 {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if len(i.docs) == 0 {
		return nil
	}
	n := float64(len(i.docs))
	avgdl := float64(i.total) / n
	if avgdl <= 0 {
		avgdl = 1
	}
	scores := make(map[string]float64)
	for term := range q.tf {
		list := i.postings[term]
		if len(list) == 0 {
			continue
		}
		df := float64(len(list))
		// The +1 keeps the IDF positive for a term that appears in every
		// document, so a common query term cannot push scores below zero.
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		for key, tf := range list {
			e := i.docs[key]
			dl := float64(e.tokens)
			denom := float64(tf) + bm25K1*(1-bm25B+bm25B*dl/avgdl)
			if denom <= 0 {
				continue
			}
			scores[key] += idf * (float64(tf) * (bm25K1 + 1)) / denom
		}
	}
	hits := make([]Hit, 0, len(scores))
	for key, score := range scores {
		if score <= 0 {
			continue
		}
		hits = append(hits, Hit{Document: i.docs[key].Document, Score: score})
	}
	// The URL tie-break keeps two runs over the same index in the same order.
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].Score != hits[b].Score {
			return hits[a].Score > hits[b].Score
		}
		return hits[a].URL < hits[b].URL
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// Stats reports what the index holds.
func (i *Index) Stats() Stats {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return Stats{
		Docs:    len(i.docs),
		Terms:   len(i.postings),
		Domains: len(i.domains),
		Bytes:   i.bytesLocked(),
		Path:    i.opts.Path,
	}
}

// Domains lists the distinct document domains, sorted.
func (i *Index) Domains() []string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]string, 0, len(i.domains))
	for domain := range i.domains {
		out = append(out, domain)
	}
	sort.Strings(out)
	return out
}

// Save writes the whole index to opts.Path with a temporary file and a rename,
// so a reader never sees a half-written file. A memory-only index has nothing to
// persist and reports success.
//
// The snapshot is copied under the lock and written outside it: a seeding
// request must not block searches for the length of a disk write. A document
// added during the write lands in the next save, never in a torn file.
func (i *Index) Save() error {
	if i.opts.Path == "" {
		return nil
	}
	i.mu.RLock()
	snap := snapshot{Version: snapshotVersion, SavedAt: time.Now().UTC(), Docs: make([]Document, 0, len(i.docs))}
	for _, e := range i.docs {
		snap.Docs = append(snap.Docs, e.Document)
	}
	i.mu.RUnlock()
	sort.Slice(snap.Docs, func(a, b int) bool { return snap.Docs[a].URL < snap.Docs[b].URL })
	return writeSnapshot(i.opts.Path, snap)
}

// Close persists the index. There is no file handle to release between saves, so
// Close is safe to call more than once and the in-memory view stays usable after
// it.
func (i *Index) Close() error { return i.Save() }

// putLocked stores one document and refreshes every derived structure. The
// caller holds the write lock and has already validated key.
func (i *Index) putLocked(key string, doc Document) {
	if _, exists := i.docs[key]; exists {
		i.removeLocked(key)
	}
	doc.URL = strings.TrimSpace(doc.URL)
	doc.Title = strings.TrimSpace(doc.Title)
	doc.Text = truncateRunes(strings.TrimSpace(doc.Text), maxTextRunes)
	doc.Domain = domainOf(doc.URL)
	if doc.FetchedAt.IsZero() {
		// An undated document would sort as the oldest and be evicted first;
		// treating it as "fetched now" makes the behaviour match the intent of a
		// caller that simply did not have a timestamp.
		doc.FetchedAt = time.Now().UTC()
	} else {
		doc.FetchedAt = doc.FetchedAt.UTC()
	}
	if doc.Hash == "" {
		doc.Hash = contentHash(doc.Title, doc.Text)
	}
	// The title is indexed with the body: a page titled "Kubernetes probes" is
	// about probes even when the body opens with release notes. It also counts
	// towards the document length, which is what Search normalizes by.
	terms := analyze(doc.Title + "\n" + doc.Text)
	e := &entry{Document: doc, tf: terms.tf, tokens: terms.tokens}
	i.docs[key] = e
	for term, freq := range e.tf {
		list := i.postings[term]
		if list == nil {
			list = map[string]int{}
			i.postings[term] = list
		}
		list[key] = freq
	}
	i.total += e.tokens
	if e.Domain != "" {
		i.domains[e.Domain]++
	}
}

// removeLocked drops one document and every posting that points at it.
func (i *Index) removeLocked(key string) bool {
	e, ok := i.docs[key]
	if !ok {
		return false
	}
	for term := range e.tf {
		if list := i.postings[term]; list != nil {
			delete(list, key)
			if len(list) == 0 {
				delete(i.postings, term)
			}
		}
	}
	i.total -= e.tokens
	if e.Domain != "" {
		if i.domains[e.Domain]--; i.domains[e.Domain] <= 0 {
			delete(i.domains, e.Domain)
		}
	}
	delete(i.docs, key)
	return true
}

// evictLocked trims the index back to MaxDocs, oldest FetchedAt first.
func (i *Index) evictLocked() {
	for len(i.docs) > i.opts.MaxDocs {
		oldestKey := ""
		var oldest time.Time
		for key, e := range i.docs {
			if oldestKey == "" || e.FetchedAt.Before(oldest) ||
				(e.FetchedAt.Equal(oldest) && key < oldestKey) {
				oldestKey, oldest = key, e.FetchedAt
			}
		}
		if !i.removeLocked(oldestKey) {
			return
		}
	}
}

// bytesLocked estimates the heap the index holds.
func (i *Index) bytesLocked() int64 {
	var n int64
	for _, e := range i.docs {
		n += int64(len(e.URL)+len(e.Title)+len(e.Text)+len(e.Domain)+len(e.Hash)) + docOverhead
	}
	for term, list := range i.postings {
		n += int64(len(term)) + termOverhead + int64(len(list))*postingOverhead
	}
	return n
}

// Per-entry fixed costs, so Bytes does not report a 20k-document index as
// "20 bytes". The numbers are map/struct bookkeeping, rounded, not measured.
const (
	docOverhead     = 96
	termOverhead    = 32
	postingOverhead = 24
)

// terms is the tokenization of one text: frequencies plus the token count.
type terms struct {
	tf     map[string]int
	tokens int
}

// analyze tokenizes text into term frequencies.
func analyze(text string) terms {
	tokens := tokenize(text)
	if len(tokens) == 0 {
		return terms{}
	}
	tf := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		tf[tok]++
	}
	return terms{tf: tf, tokens: len(tokens)}
}

// docKey is the identity of a document: the canonical URL, so the same page
// reached through a tracking parameter, a fragment or a "www." alias updates one
// entry instead of creating three.
func docKey(rawURL string) (string, error) {
	canonical, err := search.Canonical(rawURL)
	if err != nil {
		return "", fmt.Errorf("index: url %q: %w", rawURL, err)
	}
	return canonical, nil
}

// domainOf extracts the host a document belongs to, without the "www." alias
// that would otherwise split one site into two domains.
func domainOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

// contentHash fingerprints a document's title and text so a later caller can
// tell two versions of a page apart without storing both.
func contentHash(title, text string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

// truncateRunes cuts s to at most n runes, never inside one.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}
