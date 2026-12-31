package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/astralabs/tavilyd/internal/cache"
	"github.com/astralabs/tavilyd/internal/extract"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/usage"
	"github.com/astralabs/tavilyd/internal/vector"
)

// The /exa/* endpoints implement Exa's public request/response shapes on top of
// the local discovery/extraction/rerank pipeline. They are a compatibility
// facade: results are ours, not Exa's index, and costDollars is always 0.

type exaSearchRequest struct {
	Query              string          `json:"query"`
	Type               string          `json:"type"`
	NumResults         *int            `json:"numResults"`
	Contents           json.RawMessage `json:"contents"`
	IncludeDomains     []string        `json:"includeDomains"`
	ExcludeDomains     []string        `json:"excludeDomains"`
	StartPublishedDate string          `json:"startPublishedDate"`
	EndPublishedDate   string          `json:"endPublishedDate"`
	Category           string          `json:"category"`
}

type exaContentsOptions struct {
	Text       json.RawMessage `json:"text"`
	Highlights json.RawMessage `json:"highlights"`
	Summary    json.RawMessage `json:"summary"`
}

type exaSearchResult struct {
	ID            string   `json:"id"`
	Title         string   `json:"title,omitempty"`
	URL           string   `json:"url"`
	PublishedDate string   `json:"publishedDate,omitempty"`
	Author        string   `json:"author,omitempty"`
	Image         string   `json:"image,omitempty"`
	Favicon       string   `json:"favicon,omitempty"`
	Text          string   `json:"text,omitempty"`
	Highlights    []string `json:"highlights,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	// SemanticScore is the cosine similarity between the query and this result,
	// present only when the embedding blend actually ran.
	SemanticScore float64 `json:"semantic_score,omitempty"`
	// Score is the value the response is ordered by, on Exa's 0..1 scale.
	Score float64 `json:"score"`
	// blend carries Score during ranking before the slice is sorted.
	blend float64
}

type exaSearchResponse struct {
	RequestID          string            `json:"requestId"`
	Results            []exaSearchResult `json:"results"`
	SearchTime         float64           `json:"searchTime"`
	ResolvedSearchType string            `json:"resolvedSearchType"`
	CostDollars        map[string]any    `json:"costDollars"`
}

type exaContentsRequest struct {
	IDs        []string        `json:"ids"`
	URLs       []string        `json:"urls"`
	Text       json.RawMessage `json:"text"`
	Highlights json.RawMessage `json:"highlights"`
	Summary    json.RawMessage `json:"summary"`
}

type exaContentsResponse struct {
	RequestID   string            `json:"requestId"`
	Results     []exaSearchResult `json:"results"`
	Statuses    []exaStatus       `json:"statuses,omitempty"`
	CostDollars map[string]any    `json:"costDollars"`
}

type exaStatus struct {
	ID     string    `json:"id"`
	Status string    `json:"status"`
	Error  *exaError `json:"error,omitempty"`
}

type exaError struct {
	Tag     string `json:"tag"`
	Message string `json:"message"`
}

type exaAPIError struct {
	RequestID string `json:"requestId"`
	Error     string `json:"error"`
	Tag       string `json:"tag"`
}

func exaErrorf(w http.ResponseWriter, r *http.Request, status int, tag, msg string) {
	writeJSON(w, status, exaAPIError{RequestID: RequestID(r.Context()), Error: msg, Tag: tag})
}

// wants reports whether an Exa content option is enabled. Exa accepts either a
// boolean or an options object; anything non-null/non-false counts as enabled.
func wants(raw json.RawMessage) bool {
	b := strings.TrimSpace(string(raw))
	if b == "" || b == "null" || b == "false" || b == "0" {
		return false
	}
	return true
}

func exaMaxChars(raw json.RawMessage) int {
	var obj struct {
		MaxCharacters int `json:"maxCharacters"`
	}
	if len(raw) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, &obj)
	}
	if obj.MaxCharacters > 0 {
		return obj.MaxCharacters
	}
	return 0
}

func exaSearchDepth(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "lite":
		return "fast"
	case "deep", "deep-lite":
		return "advanced"
	default:
		return "basic"
	}
}

// resolvedSearchType values. Exa reports which engine actually served a search;
// ours are the only two things that can happen here.
const (
	exaResolvedNeural  = "neural"
	exaResolvedKeyword = "keyword"
)

// exaNeuralType reports whether an Exa search type asks for embedding ranking.
// "lite" and "fast" are latency-optimised keyword modes in Exa's vocabulary and
// stay keyword-only; so does an omitted type, which keeps today's behaviour for
// every client that relied on it.
func exaNeuralType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "neural", "auto", "deep":
		return true
	default:
		return false
	}
}

// exaFindSimilarRequest is POST /exa/findSimilar: a page URL already in the
// index, or a free-text query.
type exaFindSimilarRequest struct {
	URL        string `json:"url"`
	Query      string `json:"query"`
	NumResults *int   `json:"numResults"`
}

type exaFindSimilarResult struct {
	ID    string  `json:"id"`
	URL   string  `json:"url"`
	Title string  `json:"title,omitempty"`
	Score float64 `json:"score"`
}

type exaFindSimilarResponse struct {
	RequestID   string                 `json:"requestId"`
	Results     []exaFindSimilarResult `json:"results"`
	CostDollars map[string]any         `json:"costDollars"`
}

func (r *exaSearchRequest) validated() (*ValidatedSearch, exaContentsOptions, error) {
	q := strings.TrimSpace(r.Query)
	if q == "" {
		return nil, exaContentsOptions{}, fmt.Errorf("query is required")
	}
	if len([]rune(q)) > 400 {
		return nil, exaContentsOptions{}, fmt.Errorf("query must be at most 400 characters")
	}
	n := 10
	if r.NumResults != nil {
		n = *r.NumResults
	}
	if n < 1 {
		return nil, exaContentsOptions{}, fmt.Errorf("numResults must be at least 1")
	}
	if n > 20 {
		// The local engine caps at 20; Exa allows up to 100. Clamp rather than
		// fail so an Exa client with numResults=50 still gets results.
		n = 20
	}
	var opts exaContentsOptions
	if len(r.Contents) > 0 {
		if err := json.Unmarshal(r.Contents, &opts); err != nil {
			return nil, opts, fmt.Errorf("contents: %w", err)
		}
	}
	v := &ValidatedSearch{
		Query:                q,
		SearchDepth:          exaSearchDepth(r.Type),
		MaxResults:           n,
		ChunksPerSource:      3,
		Topic:                "general",
		IncludeDomains:       r.IncludeDomains,
		ExcludeDomains:       r.ExcludeDomains,
		StartDate:            r.StartPublishedDate,
		EndDate:              r.EndPublishedDate,
		IncludeRawContent:    RawContentMode{Enabled: wants(opts.Text)},
		IncludeImages:        true,
		IncludeFavicon:       true,
		IncludePublishedDate: true,
	}
	return v, opts, nil
}

// HandleExaSearch implements POST /exa/search.
func (s *Server) HandleExaSearch(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	timings := observability.NewTimings()
	var req exaSearchRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.authenticate(r, ""); err != nil {
		exaErrorf(w, r, http.StatusUnauthorized, "INVALID_API_KEY", "missing or invalid API key")
		return
	}
	v, opts, err := req.validated()
	if err != nil {
		exaErrorf(w, r, http.StatusBadRequest, "INVALID_REQUEST_BODY", err.Error())
		return
	}
	// Exa clients often request per-result images; image extraction adds a
	// little page work, so the facade gets a small grace window over the core
	// 6 s search deadline. Tavily's /search keeps the hard 6 s budget.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestDeadline+2*time.Second)
	defer cancel()
	if r.URL.Query().Get("nocache") == "1" {
		ctx = extract.WithNoCache(ctx)
	}
	key := cache.SearchKeyInput{
		Query: v.Query, SearchDepth: v.SearchDepth, MaxResults: v.MaxResults, Topic: v.Topic,
		TimeRange: v.TimeRange, IncludeDomains: v.IncludeDomains, ExcludeDomains: v.ExcludeDomains,
		IncludeRawContent: v.IncludeRawContent.Enabled, IncludeImages: v.IncludeImages,
		ChunksPerSource: v.ChunksPerSource, RawText: v.IncludeRawContent.Text,
		IncludeDomainsMode: v.IncludeDomainsMode, ExactMatch: v.ExactMatch,
		StartDate: v.StartDate, EndDate: v.EndDate, MaxAgeHours: v.MaxAgeHours,
		CacheVersion: s.cfg.CacheVersion,
	}.Key()

	raw, _, err := s.cache.DoWith(ctx, key, s.cfg.CacheTTL, func(ctx context.Context) ([]byte, bool, error) {
		p, cacheable, perr := s.runSearch(ctx, v, timings)
		if perr != nil {
			return nil, false, perr
		}
		b, merr := json.Marshal(p)
		return b, cacheable, merr
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			exaErrorf(w, r, http.StatusGatewayTimeout, "TIMEOUT", "search timed out")
			return
		}
		exaErrorf(w, r, http.StatusBadGateway, "SEARCH_FAILED", err.Error())
		return
	}
	var payload searchPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		exaErrorf(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "invalid search payload")
		return
	}
	s.finishTimings(timings)
	w.Header().Set("X-Timing", timings.Header())
	// Same scorer as /search, so the same provenance headers: a facade over a
	// degraded reranker must not look healthier than the API it mirrors.
	setRerankHeaders(w, payload.Rerank)
	credits := 1
	if v.SearchDepth == "advanced" {
		credits = 2
	}
	var outChars int
	for _, res := range payload.Results {
		outChars += len(res.Content)
	}
	s.recordUsage(r.Context(), usage.Delta{
		Credits: int64(credits), TokensIn: approxTokens(v.Query), TokensOut: int64((outChars + 3) / 4),
	})
	textWanted := wants(opts.Text)
	highlightsWanted := wants(opts.Highlights)
	// Exa's "neural" types ask for meaning-based ranking. The candidate set still
	// comes from local discovery - this deployment has no crawler-scale index -
	// but the order inside it is a real embedding blend, and resolvedSearchType
	// says which ranking actually ran instead of echoing the request.
	resolved := exaResolvedKeyword
	semanticScores, semanticWeight := s.exaSemanticScores(ctx, r, req.Type, v.Query, payload.Results)
	if len(semanticScores) > 0 && len(semanticScores) == len(payload.Results) {
		resolved = exaResolvedNeural
	}
	out := make([]exaSearchResult, 0, len(payload.Results))
	for i, res := range payload.Results {
		item := exaSearchResult{
			ID: res.URL, Title: res.Title, URL: res.URL,
			Favicon: derefString(res.Favicon),
			blend:   res.Score,
		}
		// Cosine is not on the same scale as the rerank score, but both live in
		// [0,1] after normalization, so a convex blend is meaningful and
		// SEMANTIC_WEIGHT is the one knob that moves it.
		if resolved == exaResolvedNeural && i < len(semanticScores) {
			item.SemanticScore = round4(semanticScores[i])
			item.blend = blendScore(res.Score, semanticScores[i], semanticWeight)
		}
		item.Score = round4(item.blend)
		if res.PublishedDate != nil {
			item.PublishedDate = *res.PublishedDate
		}
		if len(res.Images) > 0 {
			item.Image = res.Images[0]
		}
		if textWanted {
			item.Text = res.Content
			if res.RawContent != nil && *res.RawContent != "" {
				item.Text = *res.RawContent
			}
			if lim := exaMaxChars(opts.Text); lim > 0 && len(item.Text) > lim {
				item.Text = item.Text[:lim]
			}
		}
		if highlightsWanted && strings.TrimSpace(res.Content) != "" {
			item.Highlights = []string{res.Content}
		}
		out = append(out, item)
	}
	if resolved == exaResolvedNeural {
		// Blend descending, URL ascending: two runs over the same payload must
		// return the same order, or a client's pagination would drift.
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].blend != out[j].blend {
				return out[i].blend > out[j].blend
			}
			return out[i].URL < out[j].URL
		})
	}
	writeJSON(w, http.StatusOK, exaSearchResponse{
		RequestID:          RequestID(r.Context()),
		Results:            out,
		SearchTime:         float64(time.Since(start).Microseconds()) / 1000,
		ResolvedSearchType: resolved,
		CostDollars:        map[string]any{"total": 0},
	})
}

// exaSemanticScores embeds the query and each candidate's title plus snippet and
// returns their cosine similarity. A nil result means the blend did not run, and
// the caller keeps the lexical order: an embeddings outage degrades the facade
// to what it was, it never fails the search.
func (s *Server) exaSemanticScores(ctx context.Context, r *http.Request, searchType, query string, results []SearchResult) ([]float64, float64) {
	if s.semantic == nil || !exaNeuralType(searchType) || len(results) == 0 {
		return nil, 0
	}
	texts := make([]string, len(results))
	for i, res := range results {
		texts[i] = strings.TrimSpace(res.Title + " " + res.Content)
	}
	scores, err := s.semantic.Similarity(ctx, query, texts)
	if err != nil {
		s.log.Warn("exa: semantic ranking unavailable, keeping lexical order",
			"error", err, "request_id", RequestID(r.Context()), "type", searchType)
		return nil, 0
	}
	return scores, s.semantic.weight
}

// HandleExaContents implements POST /exa/contents.
func (s *Server) HandleExaContents(w http.ResponseWriter, r *http.Request) {
	var req exaContentsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.authenticate(r, ""); err != nil {
		exaErrorf(w, r, http.StatusUnauthorized, "INVALID_API_KEY", "missing or invalid API key")
		return
	}
	urls := req.IDs
	if len(urls) == 0 {
		urls = req.URLs
	}
	if len(urls) == 0 {
		exaErrorf(w, r, http.StatusBadRequest, "INVALID_REQUEST_BODY", "ids is required")
		return
	}
	if len(urls) > 20 {
		exaErrorf(w, r, http.StatusBadRequest, "INVALID_REQUEST_BODY", "at most 20 ids are allowed")
		return
	}
	if !s.enforceQuota(r.Context(), w, r, int64((len(urls)+4)/5)) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestDeadline+2*time.Second)
	defer cancel()
	if r.URL.Query().Get("nocache") == "1" {
		ctx = extract.WithNoCache(ctx)
	}
	textWanted := wants(req.Text)
	highlightsWanted := wants(req.Highlights)
	results := make([]exaSearchResult, len(urls))
	statuses := make([]exaStatus, 0)
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(1, s.cfg.FetchConcurrency))
	for i, u := range urls {
		g.Go(func() error {
			art, _, err := s.extractor.FetchPage(gctx, u, "basic", true)
			if err != nil {
				mu.Lock()
				statuses = append(statuses, exaStatus{ID: u, Status: "error", Error: &exaError{Tag: "CRAWL_FAILED", Message: truncateReason(err.Error())}})
				mu.Unlock()
				return nil
			}
			// /exa/contents is the documented way to get a page into the index
			// that /exa/findSimilar reads, so the fetch is also the indexing
			// hook. Failures stay local to the index and never fail the fetch.
			s.indexPage(gctx, u, art)
			item := exaSearchResult{ID: u, URL: u, Title: art.Title}
			if textWanted {
				item.Text = art.Markdown
				if lim := exaMaxChars(req.Text); lim > 0 && len(item.Text) > lim {
					item.Text = item.Text[:lim]
				}
			}
			if highlightsWanted {
				item.Highlights = []string{truncateAtParagraph(art.Markdown, 1000)}
			}
			if art.PublishedDate != "" {
				item.PublishedDate = art.PublishedDate
			}
			if len(art.Images) > 0 {
				item.Image = art.Images[0]
			}
			item.Favicon = derefString(faviconFor(u))
			results[i] = item
			return nil
		})
	}
	_ = g.Wait()
	out := results[:0]
	var outChars int
	for _, res := range results {
		if res.URL != "" {
			out = append(out, res)
			outChars += len(res.Text)
		}
	}
	credits := (len(out) + 4) / 5
	s.recordUsage(r.Context(), usage.Delta{Credits: int64(credits), TokensOut: int64((outChars + 3) / 4)})
	writeJSON(w, http.StatusOK, exaContentsResponse{
		RequestID:   RequestID(r.Context()),
		Results:     out,
		Statuses:    statuses,
		CostDollars: map[string]any{"total": 0},
	})
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// HandleExaFindSimilar implements POST /exa/findSimilar.
//
// It answers from the local index only: pages this replica embedded while
// serving /extract or /exa/contents. A URL that was never fetched is a 404, not
// a guess - inventing neighbours would be exactly the kind of "neural" that this
// feature exists to replace.
func (s *Server) HandleExaFindSimilar(w http.ResponseWriter, r *http.Request) {
	var req exaFindSimilarRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.authenticate(r, ""); err != nil {
		s.fail(w, r, ErrUnauthorized)
		return
	}
	if s.semantic == nil {
		s.fail(w, r, Errorf(http.StatusServiceUnavailable, "semantic layer is disabled; set SEMANTIC_ENABLED=true"))
		return
	}
	rawURL := strings.TrimSpace(req.URL)
	query := strings.TrimSpace(req.Query)
	if rawURL == "" && query == "" {
		s.fail(w, r, Errorf(http.StatusBadRequest, "one of url or query is required"))
		return
	}
	n := 10
	if req.NumResults != nil {
		n = *req.NumResults
	}
	if n < 1 || n > 25 {
		s.fail(w, r, Errorf(http.StatusBadRequest, "numResults must be between 1 and 25"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestDeadline)
	defer cancel()

	var (
		hits    []vector.Hit
		indexed bool
		err     error
	)
	if rawURL != "" {
		if _, ok := semanticDocID(rawURL); !ok {
			s.fail(w, r, Errorf(http.StatusBadRequest, "url must be an absolute URL"))
			return
		}
		// A url is an exact identity: when it is indexed, neighbours come from
		// its own vector and any query string in the body is ignored.
		hits, indexed, err = s.semantic.SimilarToURL(ctx, rawURL, n)
		if err != nil {
			s.fail(w, r, semanticFailure(err))
			return
		}
		if !indexed {
			s.fail(w, r, Errorf(http.StatusNotFound, "url not indexed yet; call /exa/contents first"))
			return
		}
	} else {
		hits, err = s.semantic.SimilarToQuery(ctx, query, n)
		if err != nil {
			s.fail(w, r, semanticFailure(err))
			return
		}
	}

	out := make([]exaFindSimilarResult, 0, len(hits))
	for _, h := range hits {
		// The metadata carries the URL as it was fetched; the store id is the
		// canonical form and only used as a fallback.
		pageURL := h.Meta["url"]
		if pageURL == "" {
			pageURL = strings.TrimPrefix(h.ID, "url:")
		}
		out = append(out, exaFindSimilarResult{
			ID:    pageURL,
			URL:   pageURL,
			Title: h.Meta["title"],
			Score: round4(h.Score),
		})
	}
	writeJSON(w, http.StatusOK, exaFindSimilarResponse{
		RequestID:   RequestID(r.Context()),
		Results:     out,
		CostDollars: map[string]any{"total": 0},
	})
}

// semanticFailure maps an embedding or lookup failure onto the error envelope.
// The upstream message is not echoed: it can carry endpoint URLs and provider
// text, which is ours to log, not the caller's to read.
func semanticFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return Errorf(http.StatusGatewayTimeout, "semantic lookup timed out")
	}
	if errors.Is(err, errSemanticDisabled) {
		return Errorf(http.StatusServiceUnavailable, "semantic layer is disabled; set SEMANTIC_ENABLED=true")
	}
	return Errorf(http.StatusBadGateway, "semantic lookup failed")
}
