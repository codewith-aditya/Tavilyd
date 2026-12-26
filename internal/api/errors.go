package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/astralabs/tavilyd/internal/observability"
)

// APIError is the Tavily-style error envelope.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("%d: %s", e.Status, e.Message) }

// Errorf builds an APIError.
func Errorf(status int, format string, args ...any) *APIError {
	return &APIError{Status: status, Message: fmt.Sprintf(format, args...)}
}

var (
	// ErrUnauthorized is returned when the API key is missing or wrong.
	ErrUnauthorized = &APIError{Status: http.StatusUnauthorized, Message: "Unauthorized: missing or invalid API key"}
	// ErrConcurrencyLimited is returned when a caller already has its allowed number
	// of /crawl or /map requests running. It is a 429 because the remedy is the same as
	// for a rate limit - wait for one to finish - and Retry-After carries the hint.
	ErrConcurrencyLimited = &APIError{Status: http.StatusTooManyRequests, Message: "Too many concurrent crawl/map requests for this key"}
	// ErrRateLimited is returned by the limiter.
	ErrRateLimited = &APIError{Status: http.StatusTooManyRequests, Message: "Rate limit exceeded"}
	// ErrBadGateway signals an upstream dependency failed.
	ErrBadGateway = &APIError{Status: http.StatusBadGateway, Message: "Upstream search service unavailable"}
	// ErrGatewayTimeout signals the request deadline elapsed with no results.
	ErrGatewayTimeout = &APIError{Status: http.StatusGatewayTimeout, Message: "Request timed out"}
)

type errorBody struct {
	Detail struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id,omitempty"`
	} `json:"detail"`
}

// writeJSON serializes v with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeError renders {"detail":{"error":"..."}} with the right status.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	msg := "Internal server error"
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		status = apiErr.Status
		msg = apiErr.Message
	}
	var body errorBody
	body.Detail.Error = msg
	// The id is echoed in the body as well as the header: a customer pasting
	// "500" into a ticket usually has the body, not the headers.
	body.Detail.RequestID = RequestID(r.Context())
	if status == http.StatusTooManyRequests {
		if ra := w.Header().Get("Retry-After"); ra == "" {
			w.Header().Set("Retry-After", "1")
		}
	}
	logRequestFailure(r, status, msg, err)
	writeJSON(w, status, body)
}

// logRequestFailure emits exactly one structured line per failed request, so a
// report of "request <id> returned 400/500" is a single grep hit carrying the
// route, the message and the wrapped cause.
//
// Levels: 5xx is an incident (Error), other 4xx is a caller mistake worth having
// (Info), 401/404/429 are what bots produce all day (Debug).
func logRequestFailure(r *http.Request, status int, msg string, err error) {
	log := observability.FromContext(r.Context())
	attrs := []any{
		"route", r.Pattern,
		"status", status,
		"outcome", outcomeOf(status),
		"message", msg,
	}
	if err != nil {
		attrs = append(attrs, "error", err.Error())
	}
	if cause := errors.Unwrap(err); cause != nil {
		attrs = append(attrs, "cause", cause.Error())
	}
	switch {
	case status >= 500:
		log.Error("request failed", attrs...)
	case status == http.StatusUnauthorized || status == http.StatusNotFound || status == http.StatusTooManyRequests:
		log.Debug("request rejected", attrs...)
	default:
		log.Info("request failed", attrs...)
	}
}

// decodeJSON reads a size-limited JSON body with unknown fields ignored.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return Errorf(http.StatusUnprocessableEntity, "Invalid JSON body: %v", err)
	}
	return nil
}

// setRetryAfter writes a Retry-After header in whole seconds.
func setRetryAfter(w http.ResponseWriter, d int64) {
	if d < 1 {
		d = 1
	}
	w.Header().Set("Retry-After", strconv.FormatInt(d, 10))
}
