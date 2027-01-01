package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/astralabs/tavilyd/internal/extract"
	"github.com/astralabs/tavilyd/internal/index"
	"github.com/astralabs/tavilyd/internal/usage"
)

// Local index endpoints.
//
//	POST   /index        fetch and store pages (admin)
//	GET    /index/stats  corpus counters (read-only)
//	DELETE /index?url=   forget one page (admin)
//
// The corpus is what POST /search answers with when the caller sends
// "index_only": true. Seeding decides what every later local answer can
// contain, so the writing routes use ADMIN_KEY, exactly like /keys, and they are
// mounted only when that credential exists. A deployment that turns the index on
// without ADMIN_KEY still serves index_only searches - they can only ever be
// empty - and can watch /index/stats.

const (
	// indexSeedMaxURLs matches /extract: a request is a seeding batch, not a
	// crawl.
	indexSeedMaxURLs = 20

	// indexSeedTimeout is the budget of one seeding request. Twenty pages at
	// FETCH_BASIC_TIMEOUT do not fit REQUEST_DEADLINE, and seeding is an operator
	// action rather than an interactive query, so it gets its own ceiling.
	// It stays under the default HTTP_WRITE_TIMEOUT so the response can be sent.
	indexSeedTimeout = 25 * time.Second

	// indexExcerptRunes is the content cap of one index-only result. Tavily's
	// content field is a snippet, and a caller that wants the page can /extract it.
	indexExcerptRunes = 600

	// searchSourceHeader explains where a /search answer came from.
	searchSourceHeader   = "X-Search-Source"
	searchSourceIndex    = "index"
	searchSourceDisabled = "disabled"
)

// PageFetcher is the part of extract.Extractor that POST /index drives. It is an
// interface so the seeding handler can be tested without a network fetch.
type PageFetcher interface {
	FetchPage(ctx context.Context, rawURL, depth string, includeImages bool) (*extract.Article, int, error)
}

// indexRequest is the POST /index body. StringList also accepts a bare string,
// like /extract, because a client sending one URL should not get a 422.
type indexRequest struct {
	URLs StringList `json:"urls"`
	// Depth "advanced" seeds through the browser tier, which is the only way a
	// JavaScript-rendered page contributes more than its static shell. Basic is the
	// default because it is one fetch instead of a render.
	Depth string `json:"depth"`
}

// indexFailure is one URL that could not be fetched or stored.
type indexFailure struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}

// indexResponse is the POST /index body.
type indexResponse struct {
	Indexed int            `json:"indexed"`
	Failed  []indexFailure `json:"failed"`
}

// validateIndexURLs applies /extract's URL rules: absolute http(s), at most
// indexSeedMaxURLs, deduplicated, and at least one usable entry.
func validateIndexURLs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("urls is required")
	}
	if len(raw) > indexSeedMaxURLs {
		return nil, fmt.Errorf("max %d urls are allowed", indexSeedMaxURLs)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("invalid url %q", entry)
		}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil, errors.New("urls is required")
	}
	return out, nil
}

// HandleIndex implements POST /index.
func (s *Server) HandleIndex(w http.ResponseWriter, r *http.Request) {
	if s.indexer == nil {
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	if !s.adminAuthorized(r) {
		writeError(w, r, ErrUnauthorized)
		return
	}
	var req indexRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	urls, err := validateIndexURLs(req.URLs)
	if err != nil {
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	depth := strings.ToLower(strings.TrimSpace(req.Depth))
	if depth == "" {
		depth = "basic"
	}
	if depth != "basic" && depth != "advanced" {
		writeError(w, r, Errorf(http.StatusBadRequest, "depth must be one of: basic, advanced"))
		return
	}
	if s.fetcher == nil {
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "page extraction is not configured"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), indexSeedTimeout)
	defer cancel()
	if r.URL.Query().Get("nocache") == "1" {
		ctx = extract.WithNoCache(ctx)
	}

	docs := make([]index.Document, len(urls))
	errs := make([]error, len(urls))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.fetchConcurrency())
	for i, pageURL := range urls {
		g.Go(func() error {
			art, _, ferr := s.fetcher.FetchPage(gctx, pageURL, depth, false)
			if ferr != nil {
				errs[i] = ferr
				return nil
			}
			// BM25 should see clean text; markdown is the fallback because some
			// pages produce one and not the other.
			text := strings.TrimSpace(art.Text)
			if text == "" {
				text = strings.TrimSpace(art.Markdown)
			}
			if text == "" {
				errs[i] = errors.New("page has no text")
				return nil
			}
			docs[i] = index.Document{
				URL: pageURL, Title: art.Title, Text: text, FetchedAt: time.Now().UTC(),
			}
			return nil
		})
	}
	_ = g.Wait()

	failed := make([]indexFailure, 0)
	stored := make([]index.Document, 0, len(docs))
	for i, doc := range docs {
		if doc.URL == "" {
			reason := "extraction failed"
			if errs[i] != nil {
				reason = publicError(errs[i])
			}
			failed = append(failed, indexFailure{URL: urls[i], Error: reason})
			continue
		}
		stored = append(stored, doc)
	}
	if len(stored) > 0 {
		if err := s.indexer.Add(stored...); err != nil {
			s.log.Error("index update failed", "error", err)
			writeError(w, r, Errorf(http.StatusInternalServerError, "index update failed"))
			return
		}
		// The pages are live in memory after Add, but a seed that does not
		// survive a restart is not what a 201 promises, so a failed write is
		// reported instead of being logged and forgotten.
		if err := s.indexer.Save(); err != nil {
			s.log.Error("index save failed", "error", err)
			writeError(w, r, Errorf(http.StatusInternalServerError, "index could not be persisted"))
			return
		}
	}
	s.log.Info("index seeded", "indexed", len(stored), "failed", len(failed),
		"docs", s.indexer.Stats().Docs)
	writeJSON(w, http.StatusCreated, indexResponse{Indexed: len(stored), Failed: failed})
}

// HandleIndexStats implements GET /index/stats. It needs no credential: it
// exposes counts, never text, and a probe watching corpus size is the point.
func (s *Server) HandleIndexStats(w http.ResponseWriter, r *http.Request) {
	if s.indexer == nil {
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	writeJSON(w, http.StatusOK, s.indexer.Stats())
}

// HandleIndexDelete implements DELETE /index?url=...
func (s *Server) HandleIndexDelete(w http.ResponseWriter, r *http.Request) {
	if s.indexer == nil {
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	if !s.adminAuthorized(r) {
		writeError(w, r, ErrUnauthorized)
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("url"))
	if raw == "" {
		writeError(w, r, Errorf(http.StatusBadRequest, "url is required"))
		return
	}
	if u, err := url.Parse(raw); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		writeError(w, r, Errorf(http.StatusBadRequest, "invalid url %q", raw))
		return
	}
	if !s.indexer.Remove(raw) {
		writeError(w, r, Errorf(http.StatusNotFound, "url is not indexed"))
		return
	}
	if err := s.indexer.Save(); err != nil {
		s.log.Error("index save failed", "error", err)
		writeError(w, r, Errorf(http.StatusInternalServerError, "index could not be persisted"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveIndexOnly answers POST /search from the local index.
//
// It never falls back to discovery: a caller that asked for the local corpus must
// not silently receive the public web instead. Zero hits is an ordinary 200 with
// an empty list, and a deployment without the index answers the same way with
// X-Search-Source: disabled so the empty list has a visible reason.
func (s *Server) serveIndexOnly(w http.ResponseWriter, r *http.Request, v *ValidatedSearch, start time.Time) {
	source := searchSourceIndex
	results := []SearchResult{}
	var outChars int
	if s.indexer == nil {
		source = searchSourceDisabled
	} else {
		for i, hit := range s.indexer.Search(v.Query, v.MaxResults) {
			content := indexExcerpt(hit.Text, indexExcerptRunes)
			outChars += len(content)
			results = append(results, SearchResult{
				ID: resultID(hit.URL, i), Title: hit.Title, URL: hit.URL,
				Content: content, Score: round4(hit.Score),
			})
		}
	}
	w.Header().Set(searchSourceHeader, source)
	// The local index ranks with its own scoring, never with the cross-encoder, so
	// the rerank provenance is "none" rather than a guess at the GPU's opinion.
	setRerankHeaders(w, nil)

	credits := 1
	if v.SearchDepth == "advanced" {
		credits = 2
	}
	// Quota and usage behave exactly as on the discovery path: the caller asked
	// for a search and got one, so a local answer must not become free by accident.
	s.recordUsage(r.Context(), usage.Delta{
		Credits: int64(credits), TokensIn: approxTokens(v.Query),
		TokensOut: int64((outChars + 3) / 4),
	})
	resp := SearchResponse{
		Query: v.Query, Images: []any{}, Results: results,
		ResponseTime: seconds(start), RequestID: RequestID(r.Context()),
		// A local answer is still an answer to this caller's request, so it echoes
		// the session like the discovery path does.
		SessionID: v.SessionID,
	}
	if v.IncludeUsage {
		resp.Usage = &Usage{Credits: credits}
	}
	if v.AutoParameters {
		resp.AutoParameters = autoParameters(v)
	}
	if bool(v.IncludeAnswer) {
		// The local path never calls a model; saying so is more useful than a null
		// the caller has to interpret.
		w.Header().Set("X-Answer-Status", "unavailable")
	}
	writeJSON(w, http.StatusOK, resp)
}

// indexExcerpt returns at most n runes, cut at a word boundary when one is close
// enough, so a snippet does not end mid-word.
func indexExcerpt(text string, n int) string {
	text = strings.TrimSpace(text)
	if len([]rune(text)) <= n {
		return text
	}
	cut := truncateRunes(text, n)
	if i := strings.LastIndexAny(cut, " \n\t"); i > len(cut)/2 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut)
}

// fetchConcurrency is the per-request fetch fan-out, shared with /extract.
func (s *Server) fetchConcurrency() int {
	if s.cfg == nil || s.cfg.FetchConcurrency < 1 {
		return 1
	}
	return s.cfg.FetchConcurrency
}

// adminSurfaceEnabled reports whether an administrative credential exists. It is
// the gate for mounting write routes: without it, a route that could never be
// authorised should look like a route that does not exist.
func (s *Server) adminSurfaceEnabled() bool {
	return s.adminAuth != nil && s.adminAuth.Enabled()
}
