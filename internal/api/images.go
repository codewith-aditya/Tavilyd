package api

// POST /images: a dedicated image search over the same SearXNG instance the
// other routes use, with the image category forced.
//
// Why a route instead of `include_images` on /search: that flag decorates a web
// search with the pictures on the pages it happened to extract, which is a
// different question ("what images are on the results of this query") from the
// one an agent asks when it wants a picture ("what images answer this query").
// /images asks the image engines directly, one SearXNG request per query, and
// reports per-query statuses so a ten-query fan-out that loses one engine still
// answers with the other nine.
//
// What this route deliberately does not do:
//
//   - it does not fetch, verify, resize or cache the images. It returns the URLs
//     SearXNG found; a client that needs bytes fetches them itself, with its own
//     SSRF policy. Following them here would make the API a proxy for arbitrary
//     third-party URLs, which is exactly what the guard on /extract exists to
//     prevent.
//   - it does not rerank. Image results carry no snippet to score, so the whole
//     extract→chunk→cross-encoder pipeline has nothing to work with; the order is
//     the engines' own, deduplicated.
//   - it does not send the SEARCH_ENGINES list. That list is a general-web set;
//     intersecting it with categories=images can empty the answer on an instance
//     that has its image engines configured, so SearXNG picks for this category
//     (the same reasoning /news applies to categories=news).
//   - it does not take a language or safe_search field. The instance's own
//     defaults are used, which is the point of self-hosting the engine.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/search"
	"github.com/astralabs/tavilyd/internal/usage"
)

const (
	// imagesMaxQueries bounds one body. Every query is one upstream request, so
	// the cap is what makes the fan-out's cost predictable for an operator.
	imagesMaxQueries = 10
	// imagesMaxQueryChars is the per-query length cap. It is longer than
	// /search's 400 because an image query is often a filename or a caption.
	imagesMaxQueryChars = 512
	// imagesDefaultCount and imagesMaxCount bound max_images per query.
	imagesDefaultCount = 5
	imagesMaxCount     = 20
	// imagesDaysMax mirrors the news intent's window bound, because `days` is
	// mapped to time_range by the same helper.
	imagesDaysMax = newsDaysMax
	// imagesConcurrency is how many SearXNG image queries run at once. Four
	// keeps a ten-query call from arriving at the instance as a burst.
	imagesConcurrency = 4
	// imagesQueryTimeout is one query's ceiling. It is a maximum, not a promise:
	// the request's own deadline still shortcuts it, so a caller that asked for a
	// one-second request waits one second, not eight.
	imagesQueryTimeout = 8 * time.Second
)

// Per-query statuses of the images response.
const (
	imageStatusSuccess = "success"
	imageStatusFailed  = "failed"
	imageStatusTimeout = "timeout"
)

// ImageSearchRequest is the POST /images body.
type ImageSearchRequest struct {
	// Queries is the 1-10 query list. A bare string is accepted as a one-element
	// array by StringList, which is the same leniency /extract's urls offer.
	Queries StringList `json:"queries"`
	// MaxImages caps the images returned per query (1-20, default 5).
	MaxImages *int `json:"max_images"`
	// TimeRange is day|week|month|year (the d/w/m/y aliases are accepted and
	// normalized, as on /search).
	TimeRange string `json:"time_range"`
	// Days is a recency window mapped onto the same time_range helper as /news.
	// An explicit time_range wins.
	Days *int `json:"days"`
	// SessionID is the opaque client run id echoed as session_id and
	// X-Session-Id. See session.go.
	SessionID string `json:"session_id"`
	APIKey    string `json:"api_key"`
}

// ValidatedImages is the normalized, validated POST /images request.
type ValidatedImages struct {
	Queries   []string
	MaxImages int
	TimeRange string
	Days      *int
	SessionID string
}

// Validate enforces the documented limits.
func (r *ImageSearchRequest) Validate() (*ValidatedImages, error) {
	if len(r.Queries) == 0 {
		return nil, fmt.Errorf("queries is required: send an array of 1 to %d search queries", imagesMaxQueries)
	}
	if len(r.Queries) > imagesMaxQueries {
		return nil, fmt.Errorf("queries accepts at most %d queries, got %d", imagesMaxQueries, len(r.Queries))
	}
	queries := make([]string, 0, len(r.Queries))
	for i, raw := range r.Queries {
		q := strings.TrimSpace(raw)
		if q == "" {
			return nil, fmt.Errorf("queries[%d] is empty; every query must be a non-empty string", i)
		}
		if n := utf8.RuneCountInString(q); n > imagesMaxQueryChars {
			return nil, fmt.Errorf("queries[%d] must be at most %d characters, got %d", i, imagesMaxQueryChars, n)
		}
		queries = append(queries, q)
	}
	maxImages := imagesDefaultCount
	if r.MaxImages != nil {
		maxImages = *r.MaxImages
	}
	if maxImages < 1 || maxImages > imagesMaxCount {
		return nil, fmt.Errorf("max_images must be between 1 and %d", imagesMaxCount)
	}
	tr, err := normalizeTimeRange(r.TimeRange)
	if err != nil {
		return nil, err
	}
	if r.Days != nil {
		if *r.Days < 1 || *r.Days > imagesDaysMax {
			return nil, fmt.Errorf("days must be between 1 and %d", imagesDaysMax)
		}
		// An explicit time_range is the caller's own window and wins, exactly as
		// on the news intent.
		if tr == "" {
			tr = newsTimeRange(*r.Days)
		}
	}
	sessionID, err := validateSessionID(r.SessionID)
	if err != nil {
		return nil, err
	}
	return &ValidatedImages{
		Queries: queries, MaxImages: maxImages, TimeRange: tr, Days: r.Days, SessionID: sessionID,
	}, nil
}

// normalizeTimeRange maps the short aliases onto their long spelling and rejects
// anything else. It is the rule /search applies, extracted so /images cannot
// drift from it when a new alias is added there.
func normalizeTimeRange(raw string) (string, error) {
	switch tr := strings.ToLower(strings.TrimSpace(raw)); tr {
	case "d":
		return "day", nil
	case "w":
		return "week", nil
	case "m":
		return "month", nil
	case "y":
		return "year", nil
	case "", "day", "week", "month", "year":
		return tr, nil
	default:
		return "", fmt.Errorf("time_range must be one of: day, week, month, year, d, w, m, y")
	}
}

// ImageHit is one image in the response.
//
// The zero dimensions and the empty strings are omitted rather than sent as
// `0`/`""`: SearXNG does not always know the file type or the pixel size, and a
// client that reads `width: 0` would have to guess whether that means "unknown"
// or "zero pixels wide". `url` is the one field that is always present and never
// empty - an image result without one is dropped.
type ImageHit struct {
	URL       string `json:"url"`
	Thumbnail string `json:"thumbnail,omitempty"`
	Title     string `json:"title,omitempty"`
	SourceURL string `json:"source_url,omitempty"`
	Source    string `json:"source,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Format    string `json:"format,omitempty"`
}

// ImageQueryResult is the answer to one query, including its own status.
type ImageQueryResult struct {
	Query  string     `json:"query"`
	Status string     `json:"status"`
	Images []ImageHit `json:"images"`
	// Error explains a failed or timed-out query and is null on success. A
	// pointer, not omitempty, so the field is always in the object and a client
	// can rely on its presence.
	Error *string `json:"error"`
}

// ImageSearchResponse is the POST /images 200 body.
type ImageSearchResponse struct {
	Queries      []ImageQueryResult `json:"queries"`
	Count        int                `json:"count"`
	RequestID    string             `json:"request_id"`
	ResponseTime float64            `json:"response_time"`
	SessionID    string             `json:"session_id,omitempty"`
}

// HandleImages implements POST /images.
func (s *Server) HandleImages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	timings := observability.NewTimings()

	var req ImageSearchRequest
	if err := decodeJSON(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	// Auth first, like /search: a bad credential is a 401 whatever the body says.
	if err := s.authenticate(r, req.APIKey); err != nil {
		s.fail(w, r, err)
		return
	}
	// The session id is resolved before Validate so the validated request carries
	// one value, and after authenticate so a bad key stays a 401 rather than a 400.
	// The body field and the X-Session-Id header are both accepted.
	sessionID, err := sessionIDFrom(r, req.SessionID)
	if err != nil {
		s.fail(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	req.SessionID = sessionID
	v, err := req.Validate()
	if err != nil {
		s.fail(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	// From here on every response carries the caller's session, including the
	// 502 below, so a failed call is still joinable to its run.
	writeSessionHeader(w, v.SessionID)
	for i, q := range v.Queries {
		if s.blockPII(w, r, q, fmt.Sprintf("queries[%d]", i)) {
			return
		}
	}
	// One credit per request, however many queries it fans out to: the caller is
	// billed for an answer, and the query count is capped by validation.
	if !s.enforceQuota(r.Context(), w, r, 1) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestDeadline)
	defer cancel()

	results, firstErr := s.runImageQueries(ctx, v, timings)

	// A timeout is a per-query outcome, so a call where every query timed out is
	// still a 200: the caller asked for an answer within a budget and the budget
	// was the answer. Only when every query failed for another reason is there
	// nothing to report but the upstream failure, which is a 502.
	hardFailures := 0
	for _, res := range results {
		if res.Status == imageStatusFailed {
			hardFailures++
		}
	}
	if hardFailures == len(results) {
		s.finishTimings(timings)
		w.Header().Set("X-Timing", timings.Header())
		reason := "image search is unavailable"
		if firstErr != nil {
			reason = publicError(firstErr)
		}
		s.fail(w, r, Errorf(http.StatusBadGateway, "every image query failed: %s", reason))
		return
	}

	total := 0
	var inTokens int64
	for _, res := range results {
		total += len(res.Images)
		inTokens += approxTokens(res.Query)
	}
	resp := ImageSearchResponse{
		Queries:      results,
		Count:        total,
		RequestID:    RequestID(r.Context()),
		ResponseTime: seconds(start),
		SessionID:    v.SessionID,
	}
	s.finishTimings(timings)
	// Same diagnostic header /search and /extract carry: which stage spent the
	// budget, without turning on debug logging.
	w.Header().Set("X-Timing", timings.Header())
	s.recordUsage(r.Context(), usage.Delta{Credits: 1, TokensIn: inTokens})
	writeJSON(w, http.StatusOK, resp)
}

// runImageQueries answers every query with at most imagesConcurrency SearXNG
// requests in flight, and returns the per-query results in the order the caller
// sent them plus the first non-timeout failure for the 502 message.
//
// One query failing never cancels its siblings: a ten-query fan-out that loses
// one engine should answer with nine blocks and one `failed`, not with an error.
func (s *Server) runImageQueries(ctx context.Context, v *ValidatedImages, timings *observability.Timings) ([]ImageQueryResult, error) {
	results := make([]ImageQueryResult, len(v.Queries))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, imagesConcurrency)
	for i, q := range v.Queries {
		wg.Add(1)
		go func(i int, query string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				// The request deadline expired while this query was queued behind
				// the concurrency cap. Nothing was sent, so it is a timeout of the
				// call, not an upstream failure.
				results[i] = imageQueryTimeoutResult(query)
				return
			}
			res, err := s.runImageQuery(ctx, query, v, timings)
			results[i] = res
			if res.Status == imageStatusFailed {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
			}
		}(i, q)
	}
	wg.Wait()
	return results, firstErr
}

// runImageQuery asks SearXNG for one query's images and maps the answer.
func (s *Server) runImageQuery(ctx context.Context, query string, v *ValidatedImages, timings *observability.Timings) (ImageQueryResult, error) {
	budget := remaining(ctx)
	if budget <= 0 {
		return imageQueryTimeoutResult(query), context.DeadlineExceeded
	}
	if budget > imagesQueryTimeout {
		budget = imagesQueryTimeout
	}
	qctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	started := time.Now()
	// Language, safe search and engines are left to the instance: this request
	// carries no field for them, and the configured SEARCH_ENGINES list belongs
	// to the general-web category.
	found, err := s.searcher.Search(qctx, search.Query{
		Query:      query,
		Categories: "images",
		TimeRange:  v.TimeRange,
	})
	timings.Add(observability.StageSearch, time.Since(started))
	if err != nil {
		if isQueryTimeout(err, qctx) {
			return imageQueryTimeoutResult(query), err
		}
		msg := publicError(err)
		return ImageQueryResult{Query: query, Status: imageStatusFailed, Images: []ImageHit{}, Error: &msg}, err
	}
	return ImageQueryResult{
		Query: query, Status: imageStatusSuccess, Images: imageHits(found, v.MaxImages),
	}, nil
}

// imageQueryTimeoutResult builds the timeout block, whose error text is fixed so
// it cannot leak a URL or an internal address.
func imageQueryTimeoutResult(query string) ImageQueryResult {
	msg := "request timed out"
	return ImageQueryResult{Query: query, Status: imageStatusTimeout, Images: []ImageHit{}, Error: &msg}
}

// isQueryTimeout reports whether a failed image query ran out of time. Both the
// query's own budget and the request deadline count: the caller sees one status,
// not which of the two expired.
func isQueryTimeout(err error, qctx context.Context) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	return errors.Is(qctx.Err(), context.DeadlineExceeded)
}

// imageHits maps SearXNG image results onto the response shape: img_src is the
// image, url is the page that shows it, thumbnail_src is the preview, and the
// resolution field becomes two integers.
//
// Deduplication is on the image URL, because the same binary is routinely
// returned by several engines and by several positions of one engine; the first
// occurrence wins, so the order stays the engines' own. A result whose img_src is
// missing is dropped rather than published with an empty url, and max_images is
// applied after both steps so a query always fills its quota from distinct images.
func imageHits(found []search.Result, maxImages int) []ImageHit {
	hits := make([]ImageHit, 0, maxImages)
	seen := make(map[string]struct{}, len(found))
	for _, r := range found {
		url := strings.TrimSpace(r.ImgSrc)
		if url == "" {
			continue
		}
		if _, dup := seen[url]; dup {
			continue
		}
		seen[url] = struct{}{}
		width, height := search.ParseResolution(r.Resolution)
		hits = append(hits, ImageHit{
			URL:       url,
			Thumbnail: strings.TrimSpace(r.ThumbnailSrc),
			Title:     strings.TrimSpace(r.Title),
			SourceURL: strings.TrimSpace(r.URL),
			Source:    strings.TrimSpace(r.Source),
			Width:     width,
			Height:    height,
			Format:    normalizeImageFormat(r.ImgFormat),
		})
		if len(hits) >= maxImages {
			break
		}
	}
	return hits
}

// normalizeImageFormat turns the type SearXNG forwards ("image/png", "png",
// "svg+xml") into one upper-case token, so a caller can compare "PNG" without
// knowing which engine produced the row.
func normalizeImageFormat(raw string) string {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return ""
	}
	f = strings.TrimPrefix(f, "image/")
	// Structured-syntax suffixes ("svg+xml") and parameters ("jpeg; charset=x")
	// are not part of the file type a caller filters on.
	if i := strings.IndexAny(f, "+;"); i > 0 {
		f = f[:i]
	}
	return strings.ToUpper(f)
}
