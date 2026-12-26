package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/astralabs/tavilyd/internal/usage"
)

// FeedbackRequest is POST /feedback.
type FeedbackRequest struct {
	RequestID         string         `json:"request_id"`
	SessionID         string         `json:"session_id"`
	AgentScore        *float64       `json:"agent_score"`
	HumanScore        *float64       `json:"human_score"`
	ExtraScores       map[string]any `json:"extra_scores"`
	Comment           string         `json:"comment"`
	ResponseDelivered *bool          `json:"response_delivered"`
	UsedIDs           []string       `json:"used_ids"`
	UsedURLs          []string       `json:"used_urls"`
	UsedCitations     []string       `json:"used_citations"`
	URLsScores        map[string]any `json:"urls_scores"`
	APIKey            string         `json:"api_key"`
}

// HandleFeedback implements POST /feedback (stored for later ranking work).
func (s *Server) HandleFeedback(w http.ResponseWriter, r *http.Request) {
	var req FeedbackRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.authenticate(r, req.APIKey); err != nil {
		writeError(w, r, err)
		return
	}
	if len(req.Comment) > 4000 {
		writeError(w, r, Errorf(http.StatusUnprocessableEntity, "comment must be at most 4000 characters"))
		return
	}
	if len(req.UsedURLs) > 100 || len(req.UsedIDs) > 100 || len(req.UsedCitations) > 100 {
		writeError(w, r, Errorf(http.StatusUnprocessableEntity, "at most 100 used ids/urls/citations"))
		return
	}
	if s.usage == nil {
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "feedback storage unavailable"))
		return
	}
	id := uuid.NewString()
	payload, _ := json.Marshal(req)
	if err := s.usage.SaveFeedback(r.Context(), id, payload, 30*24*time.Hour); err != nil {
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "feedback storage unavailable"))
		return
	}
	if s.metrics != nil {
		s.metrics.FeedbackTotal.Inc()
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "feedback_id": id})
}

// HandleUsage implements GET /usage.
//
// The period selector makes the endpoint usable for billing:
//
//	?period=all      lifetime counters (default, backwards compatible)
//	?period=month    the current calendar month (UTC)
//	?period=2026-11  one specific month
//
// Monthly buckets are written alongside the lifetime counter, so a month rolls
// over by construction and needs no reset job.
//
// `?format=csv` returns the same numbers as an invoice line instead of a JSON
// object, and additionally accepts `from`/`to` (both YYYY-MM, inclusive) to export
// a range with a total row. The JSON shape is untouched: the export lives in
// usage_csv.go so a client that parses today's response keeps parsing it.
func (s *Server) HandleUsage(w http.ResponseWriter, r *http.Request) {
	if err := s.authenticate(r, ""); err != nil {
		writeError(w, r, err)
		return
	}
	now := time.Now().UTC()

	format, ferr := usageFormat(r.URL.Query().Get("format"))
	if ferr != nil {
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", ferr.Error()))
		return
	}
	if format == usageFormatCSV {
		s.serveUsageCSV(w, r, now)
		return
	}

	label, err := usage.PeriodLabel(r.URL.Query().Get("period"), now)
	if err != nil {
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
		return
	}
	var snap usage.Snapshot
	if s.usage != nil {
		snap, err = s.usage.SnapshotPeriod(r.Context(), APIKeyFromContext(r.Context()), label)
		if err != nil {
			writeError(w, r, Errorf(http.StatusServiceUnavailable, "usage storage unavailable"))
			return
		}
	}
	writeJSON(w, http.StatusOK, s.usageView(snap, label, now))
}

// usageView renders one period of usage. It is pure so the shape can be tested
// without Redis.
func (s *Server) usageView(snap usage.Snapshot, label string, now time.Time) map[string]any {
	periodName := "all-time"
	if label != usage.PeriodAll {
		periodName = label
	}
	view := map[string]any{
		"period": periodName, "credits": snap.Credits, "requests": snap.Requests,
		"searches": snap.Searches, "extracts": snap.Extracts, "maps": snap.Maps,
		"crawls": snap.Crawls, "research": snap.Research,
		"tokens_in": snap.TokensIn, "tokens_out": snap.TokensOut,
		"rate_limit": map[string]any{
			"rps": s.cfg.RateLimitRPS, "burst": s.cfg.RateLimitBurst,
			"rpm": s.cfg.RateLimitRPS * 60,
		},
	}
	if start, end, ok := usage.PeriodBounds(label, now); ok {
		view["period_start"] = start.Format(time.RFC3339)
		view["period_end"] = end.Format(time.RFC3339)
	}
	// Report the window the quota is actually enforced over, so a customer can
	// tell whether "credits_remaining" means this month or forever.
	quotaPeriod, limit := s.quotaWindow()
	view["quota_period"] = quotaPeriod
	view["quota_period_label"] = labelOf(quotaPeriod, now)
	view["credit_limit"] = limit
	if limit > 0 {
		remaining := limit - snap.Credits
		if remaining < 0 {
			remaining = 0
		}
		view["credits_remaining"] = remaining
	} else {
		view["credits_remaining"] = nil
	}
	if snap.LastUsed > 0 {
		view["last_used"] = time.Unix(snap.LastUsed, 0).UTC().Format(time.RFC3339)
	}
	return view
}

// labelOf resolves a quota period selector to the label the caller can compare
// against "period" in the same response.
func labelOf(period string, now time.Time) string {
	label, err := usage.PeriodLabel(period, now)
	if err != nil {
		return usage.PeriodAll
	}
	return label
}
