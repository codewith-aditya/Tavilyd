package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/astralabs/tavilyd/internal/research"
	"github.com/astralabs/tavilyd/internal/usage"
)

// ResearchRequest is the POST /research body (Tavily-compatible).
type ResearchRequest struct {
	Input          string         `json:"input"`
	Model          string         `json:"model"`
	Stream         bool           `json:"stream"`
	OutputSchema   map[string]any `json:"output_schema"`
	OutputLength   string         `json:"output_length"`
	CitationFormat string         `json:"citation_format"`
	Files          []string       `json:"files"`
	IncludeDomains []string       `json:"include_domains"`
	ExcludeDomains []string       `json:"exclude_domains"`
	// Browse asks the agent to drive a bounded browser session (see
	// docs/browse.md) in addition to search/extract. It is a request, not a
	// promise: without a configured browser pool the job runs the search-only
	// loop and reports why in browse_fallback.
	Browse bool   `json:"browse"`
	APIKey string `json:"api_key"`
	// SessionID is the caller's optional opaque session string. Unlike the other
	// endpoints it is not only echoed: it is stored on the job and returned by
	// GET /research/{request_id}, because a research job outlives the request that
	// created it and is read minutes later. See session.go.
	SessionID string `json:"session_id"`
}

func (r *ResearchRequest) validate() error {
	r.Input = strings.TrimSpace(r.Input)
	if r.Input == "" {
		return Errorf(http.StatusUnprocessableEntity, "input is required")
	}
	if len([]rune(r.Input)) > 2000 {
		return Errorf(http.StatusUnprocessableEntity, "input must be at most 2000 characters")
	}
	if r.Model == "" {
		r.Model = "auto"
	}
	switch r.Model {
	case "mini", "pro", "auto":
	default:
		return Errorf(http.StatusUnprocessableEntity, "model must be one of: mini, pro, auto")
	}
	if r.CitationFormat == "" {
		r.CitationFormat = "numbered"
	}
	switch r.CitationFormat {
	case "numbered", "mla", "apa", "chicago":
	default:
		return Errorf(http.StatusUnprocessableEntity, "citation_format must be one of: numbered, mla, apa, chicago")
	}
	switch strings.ToLower(strings.TrimSpace(r.OutputLength)) {
	case "", "standard", "short", "long":
	default:
		return Errorf(http.StatusUnprocessableEntity, "output_length must be one of: short, standard, long")
	}
	if len(r.Files) > 5 {
		return Errorf(http.StatusUnprocessableEntity, "files must contain at most 5 entries")
	}
	if len(r.IncludeDomains) > 20 || len(r.ExcludeDomains) > 20 {
		return Errorf(http.StatusUnprocessableEntity, "domains must contain at most 20 entries")
	}
	if r.OutputSchema != nil {
		if _, ok := r.OutputSchema["properties"]; !ok {
			return Errorf(http.StatusUnprocessableEntity, "output_schema must contain properties")
		}
	}
	return nil
}

// writeResearchCreateError answers a failed create.
//
// A 429 has to say which limit was hit: "you already have two jobs running" and "the
// backlog is full" call for different behaviour from the client, and the old single
// message sent both to the same remedy. The reason also goes out as a header and into
// a metric, so an operator can tell a noisy customer from an undersized queue without
// reading the code.
func (s *Server) writeResearchCreateError(w http.ResponseWriter, r *http.Request, err error) {
	var busy *research.BusyError
	if errors.As(err, &busy) {
		if s.metrics != nil {
			s.metrics.ResearchRejected.WithLabelValues(busy.Reason()).Inc()
		}
		seconds := int64(busy.RetryAfter() / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		w.Header().Set(researchReasonHeader, busy.Reason())
		writeError(w, r, Errorf(http.StatusTooManyRequests, "%s", busy.Message()))
		return
	}
	// Anything else is ours, not the caller's: the store being unreachable is a 503.
	writeError(w, r, Errorf(http.StatusServiceUnavailable, "%s", research.JobErrorText(err)))
}

// HandleResearchCreate implements POST /research.
// researchReasonHeader names which limit a create was refused by.
const researchReasonHeader = "X-Research-Reason"

func (s *Server) HandleResearchCreate(w http.ResponseWriter, r *http.Request) {
	if s.research == nil {
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "research is not configured"))
		return
	}
	var req ResearchRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.authenticate(r, req.APIKey); err != nil {
		writeError(w, r, err)
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, r, err)
		return
	}
	// A malformed session id is a syntax error like any other, so it is a 400
	// rather than the 422 the semantic limits above use. It is checked before any
	// work happens: no job, no credit, no queue slot.
	sessionID, err := sessionIDFrom(r, req.SessionID)
	if err != nil {
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	writeSessionHeader(w, sessionID)
	if s.blockPII(w, r, req.Input, "Input") {
		return
	}
	quotaCost := int64(4)
	if req.Model == "pro" {
		quotaCost = 15
	}
	if !s.enforceQuota(r.Context(), w, r, quotaCost) {
		return
	}
	var files []research.File
	words := 0
	for i, raw := range req.Files {
		data, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		if derr != nil {
			writeError(w, r, Errorf(http.StatusUnprocessableEntity, "files[%d] is not valid base64", i))
			return
		}
		text := string(data)
		words += len(strings.Fields(text))
		if words > 80000 {
			writeError(w, r, Errorf(http.StatusUnprocessableEntity, "files exceed 80000 words combined"))
			return
		}
		files = append(files, research.File{Name: fmt.Sprintf("file-%d.txt", i+1), Content: text})
	}
	job := &research.Job{
		ID:             uuid.NewString(),
		Input:          req.Input,
		Model:          req.Model,
		CitationFormat: req.CitationFormat,
		Stream:         req.Stream,
		Schema:         req.OutputSchema,
		OutputLength:   strings.ToLower(strings.TrimSpace(req.OutputLength)),
		Files:          files,
		IncludeDomains: req.IncludeDomains,
		ExcludeDomains: req.ExcludeDomains,
		Browse:         req.Browse,
		Key:            APIKeyFromContext(r.Context()),
		SessionID:      sessionID,
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestDeadline)
	defer cancel()
	_ = ctx
	ch, unsub, err := s.research.Create(r.Context(), job)
	if err != nil {
		s.writeResearchCreateError(w, r, err)
		return
	}
	credits := 4
	if job.Model == "pro" {
		credits = 15
	}
	s.recordUsage(r.Context(), usage.Delta{Credits: int64(credits), TokensIn: approxTokens(job.Input)})
	if !req.Stream {
		unsub()
		body := map[string]any{
			"request_id": job.ID, "created_at": job.CreatedAt, "status": job.Status,
			"input": job.Input, "model": job.Model, "response_time": 0,
		}
		// Echoed only when it was asked for: the Tavily body has no such field,
		// and a client that never sends it should not start seeing it.
		if req.Browse {
			body["browse"] = true
		}
		if sessionID != "" {
			body["session_id"] = sessionID
		}
		writeJSON(w, s.cfg.ResearchCreateStatus, body)
		return
	}
	defer unsub()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, Errorf(http.StatusInternalServerError, "streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// http.Server.WriteTimeout is an absolute deadline for the whole response,
	// but a research stream legitimately lives for minutes: HTTP_WRITE_TIMEOUT
	// (30s by default) used to truncate every stream mid-flight. Clear the write
	// deadline for this connection and rely on the request context plus the
	// heartbeats below to notice a peer that went away.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && s.log != nil {
		s.log.Debug("stream write deadline could not be adjusted",
			"error", err, "request_id", RequestID(r.Context()))
	}

	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			s.research.Cancel(job.ID)
			return
		case <-heartbeat.C:
			// A heartbeat that cannot be written means the peer is gone: stop the
			// job instead of spinning until the next event arrives.
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				s.research.Cancel(job.ID)
				return
			}
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			payload, _ := json.Marshal(ev)
			if _, err := w.Write([]byte("event: " + ev.Type + "\ndata: " + string(payload) + "\n\n")); err != nil {
				s.research.Cancel(job.ID)
				return
			}
			flusher.Flush()
			if ev.Type == "done" || ev.Type == "error" {
				return
			}
		}
	}
}

// HandleResearchGet implements GET /research/{request_id}.
func (s *Server) HandleResearchGet(w http.ResponseWriter, r *http.Request) {
	// Reading a report needs the same credential as creating one; authenticate
	// before anything else so an unauthenticated caller learns nothing about the
	// deployment's configuration.
	if err := s.authenticate(r, ""); err != nil {
		writeError(w, r, err)
		return
	}
	if s.research == nil {
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "research is not configured"))
		return
	}
	id := strings.TrimSpace(r.PathValue("request_id"))
	if id == "" {
		writeError(w, r, Errorf(http.StatusNotFound, "research job not found"))
		return
	}
	job, err := s.research.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, research.ErrNotFound) {
			writeError(w, r, Errorf(http.StatusNotFound, "Research task not found"))
			return
		}
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "research storage unavailable"))
		return
	}
	if job == nil {
		writeError(w, r, Errorf(http.StatusNotFound, "Research task not found"))
		return
	}
	// A job belongs to the key that created it. Jobs written before identities
	// were tracked carry the shared "anonymous" marker and stay readable; 404
	// rather than 403 avoids confirming that an id exists.
	if owner := strings.TrimSpace(job.Key); owner != "" && owner != "anonymous" && owner != APIKeyFromContext(r.Context()) {
		writeError(w, r, Errorf(http.StatusNotFound, "Research task not found"))
		return
	}
	resp := map[string]any{
		"request_id": job.ID, "created_at": job.CreatedAt, "status": job.Status, "model": job.Model,
	}
	// The job remembers the caller's session, so a poll minutes later can still be
	// joined to the run that created it.
	if job.SessionID != "" {
		resp["session_id"] = job.SessionID
		writeSessionHeader(w, job.SessionID)
	}
	// What the job asked the browser to do and what it got: a caller that sent
	// browse: true can tell "no browser here" from "the pages were refused".
	if job.Browse {
		resp["browse"] = true
	}
	if job.BrowseSteps > 0 {
		resp["browse_steps"] = job.BrowseSteps
	}
	if job.BrowseFallback != "" {
		resp["browse_fallback"] = job.BrowseFallback
	}
	status := http.StatusOK
	if job.Status == research.StatusPending || job.Status == research.StatusInProgress {
		status = http.StatusAccepted
	}
	switch job.Status {
	case research.StatusCompleted:
		if len(job.ContentJSON) > 0 {
			resp["content"] = job.ContentJSON
		} else {
			resp["content"] = job.Content
		}
		resp["sources"] = job.Sources
		resp["response_time"] = job.ResponseTime
		if r.URL.Query().Get("include_usage") == "true" {
			credits := 4
			if job.Model == "pro" {
				credits = 15
			}
			resp["usage"] = map[string]any{"credits": credits}
		}
	case research.StatusFailed:
		resp["error"] = job.Error
	}
	writeJSON(w, status, resp)
}
