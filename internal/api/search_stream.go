package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/usage"
)

// Streaming search.
//
// The pipeline is the same one a normal call uses; the only difference is that it
// reports its checkpoints instead of hiding them until the end. Two stages are
// emitted today:
//
//	discovery -> snippets from the engines, before any page is fetched
//	results   -> the reranked top-N, the same payload that gets cached
//
// A client that ignores the stages and reads only the final event gets exactly the
// non-streaming response. A cache hit skips straight to `results` with
// `cached: true`, so a repeated query costs one round trip and no engine work.
//
// The transport is SSE over POST because the request body carries the query; the
// client must use fetch/EventSource-over-POST rather than the browser EventSource
// constructor, which is GET-only. Documented in DOCS.md.

type streamMetaEvent struct {
	RequestID string `json:"request_id"`
	Query     string `json:"query"`
	Stream    bool   `json:"stream"`
}

type streamStageEvent struct {
	Stage     string         `json:"stage"`
	ElapsedMS int64          `json:"elapsed_ms"`
	Results   []SearchResult `json:"results"`
	Partial   bool           `json:"partial,omitempty"`
	Cached    bool           `json:"cached,omitempty"`
}

type streamAnswerEvent struct {
	Answer string `json:"answer"`
	Chars  int    `json:"chars"`
	Status string `json:"status,omitempty"`
}

type streamDoneEvent struct {
	Response SearchResponse `json:"response"`
	Timing   string         `json:"timing"`
	Cached   bool           `json:"cached"`
	Credits  int            `json:"credits"`
	// Rerank mirrors the X-Rerank-* headers of a JSON response. A stream cannot
	// carry them: its status line is written before the ranking runs, so the same
	// provenance is reported in the final event instead.
	Rerank *rankingInfo `json:"rerank,omitempty"`
}

type streamErrorEvent struct {
	Error     string `json:"error"`
	RequestID string `json:"request_id"`
}

// streamSearch serves POST /search when the caller sets "stream": true.
func (s *Server) streamSearch(
	w http.ResponseWriter,
	r *http.Request,
	v *ValidatedSearch,
	ctx context.Context,
	cacheKey string,
	nocache bool,
	billable bool,
) {
	rc := http.NewResponseController(w)
	start := time.Now()
	timings := observability.NewTimings()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(event string, payload any) bool {
		body, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	if !send("meta", streamMetaEvent{RequestID: RequestID(ctx), Query: v.Query, Stream: true}) {
		return
	}

	credits := 1
	if v.SearchDepth == "advanced" {
		credits = 2
	}
	wantAnswer := bool(v.IncludeAnswer)

	// Cache hit: same payload a normal call would have returned, one event.
	if !nocache {
		if raw, ok := s.cache.Get(ctx, cacheKey); ok {
			var payload searchPayload
			if err := json.Unmarshal(raw, &payload); err == nil {
				timings.Add(observability.StageCache, time.Since(start))
				s.sendStreamStage(send, "results", start, &payload, true)
				if payload.Answer != "" {
					send("answer", streamAnswerEvent{Answer: payload.Answer, Chars: len(payload.Answer)})
				} else if wantAnswer {
					send("answer", streamAnswerEvent{Status: "unavailable"})
				}
				resp := s.streamResponse(r, v, &payload, start, credits)
				s.finishTimings(timings)
				if billable {
					s.recordSearchUsage(r, v, &payload, credits)
				}
				send("done", streamDoneEvent{
					Response: resp, Timing: timings.Header(), Cached: true, Credits: credits, Rerank: payload.Rerank,
				})
				return
			}
		}
	}

	var final *searchPayload
	cacheable := false
	progress := func(stage SearchStage) {
		if stage.Payload == nil {
			return
		}
		s.sendStreamStage(send, stage.Name, start, stage.Payload, false)
	}

	payload, ok, err := s.runSearch(ctx, v, timings, progress)
	if err != nil {
		message := ErrBadGateway.Message
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			message = ErrGatewayTimeout.Message
		}
		send("error", streamErrorEvent{Error: message, RequestID: RequestID(ctx)})
		return
	}
	final, cacheable = payload, ok
	if final == nil {
		final = &searchPayload{Query: v.Query, Results: []SearchResult{}}
	}

	if wantAnswer && len(final.Results) > 0 {
		if answer, tokens, ok := s.generateAnswer(ctx, v.Query, final.Results); ok {
			final.Answer = answer
			if tokens > 0 {
				s.recordUsage(ctx, usage.Delta{TokensOut: int64(tokens)})
			}
			send("answer", streamAnswerEvent{Answer: answer, Chars: len(answer)})
		} else {
			send("answer", streamAnswerEvent{Status: "unavailable"})
		}
	}

	if final.Results == nil {
		final.Results = []SearchResult{}
	}
	if cacheable && !nocache {
		if raw, merr := json.Marshal(final); merr == nil {
			s.cache.Set(ctx, cacheKey, raw, s.cfg.CacheTTL)
		}
	}

	resp := s.streamResponse(r, v, final, start, credits)
	s.finishTimings(timings)
	if billable {
		s.recordSearchUsage(r, v, final, credits)
	}
	done := streamDoneEvent{
		Response: resp, Timing: timings.Header(), Cached: false, Credits: credits, Rerank: final.Rerank,
	}
	send("done", done)
}

func (s *Server) sendStreamStage(
	send func(string, any) bool,
	name string,
	start time.Time,
	payload *searchPayload,
	cached bool,
) {
	results := payload.Results
	if results == nil {
		results = []SearchResult{}
	}
	send("stage", streamStageEvent{
		Stage:     name,
		ElapsedMS: time.Since(start).Milliseconds(),
		Results:   results,
		Partial:   payload.Partial,
		Cached:    cached,
	})
}

// streamResponse builds the same object the non-streaming handler returns.
func (s *Server) streamResponse(
	r *http.Request,
	v *ValidatedSearch,
	payload *searchPayload,
	start time.Time,
	credits int,
) SearchResponse {
	images := payload.Images
	if images == nil {
		images = []any{}
	}
	results := payload.Results
	if results == nil {
		results = []SearchResult{}
	}
	resp := SearchResponse{
		Query:        payload.Query,
		Images:       images,
		Results:      results,
		ResponseTime: seconds(start),
		RequestID:    RequestID(r.Context()),
		// The same echo the JSON path makes, so a streamed search is joinable to
		// the caller's run on both transports.
		SessionID: v.SessionID,
	}
	if payload.Answer != "" {
		answer := payload.Answer
		resp.Answer = &answer
	}
	if r.URL.Query().Get("diagnostics") == "1" {
		resp.Diagnostics = payload.Diagnostics
	}
	// debug_ranking is reported by the same response object a JSON call would
	// return, so both transports describe the comparison identically.
	if v.DebugRanking {
		resp.RankingCompare = payload.RankingCompare
	}
	if v.IncludeUsage {
		resp.Usage = &Usage{Credits: credits}
	}
	if v.AutoParameters {
		resp.AutoParameters = autoParameters(v)
	}
	return resp
}

// recordSearchUsage mirrors the billing the non-streaming path does, so a streamed
// search costs exactly the same as a JSON one.
func (s *Server) recordSearchUsage(r *http.Request, v *ValidatedSearch, payload *searchPayload, credits int) {
	var outChars int
	for _, res := range payload.Results {
		outChars += len(res.Content)
	}
	s.recordUsage(r.Context(), usage.Delta{
		Credits:   int64(credits),
		TokensIn:  approxTokens(v.Query),
		TokensOut: int64((outChars + 3) / 4),
	})
}
