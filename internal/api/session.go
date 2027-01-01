package api

import (
	"fmt"
	"net/http"
	"unicode/utf8"
)

// Session correlation (`session_id`).
//
// Agents rarely issue one request. A run asks a question, reads the pages it got
// back, crawls a site, starts a research job - and the client that owns the run
// wants to group those calls afterwards: for an audit trail, for a support
// ticket, for per-run cost. `request_id` cannot do that (it is minted per
// request and is the server's own identifier) so the caller may attach its own
// opaque string: `session_id`.
//
// The contract, and what is deliberately *not* part of it:
//
//   - it is accepted on POST /search, /news, /crawl, /map and /research;
//   - it is echoed back as `session_id` in the JSON body and as `X-Session-Id` on
//     every response that carries it, so a client can confirm the server saw the
//     value it sent (and the idempotency store replays that header too);
//   - for /research it is persisted on the job and returned by
//     GET /research/{request_id}, because a job outlives the request that created
//     it;
//   - it is metadata only. It is not part of the search cache key, so two
//     identical queries that differ only in session_id share one cached payload;
//     it never changes result order, scoring or credit accounting; and it is
//     never forwarded to SearXNG, the reranker, the LLM prompt or a cache key. The
//     discovery query is built from the validated search parameters, and
//     ValidatedSearch is the only thing the pipeline reads.
//
// The value is validated instead of blindly echoed because it travels into
// response headers and, at the operator's choice, log lines: control characters
// (a header could be split or a log line forged), whitespace, and values that
// look like personal data are refused rather than escaped. The accepted alphabet
// is the same conservative one request ids and idempotency keys use, so a value
// that survives here is safe as a header value, a log field and a Redis key if a
// deployment ever chooses to index by it.

const (
	// SessionIDMaxLen is the longest accepted session id, in characters.
	SessionIDMaxLen = 128
	// sessionHeader carries the session id in both directions: a client may send
	// it instead of the JSON field (that is the header Tavily documents for
	// POST /feedback, so an SDK already setting it gets the echo for free), and
	// every response that has a session echoes it here, so a caller can confirm it
	// without parsing the body and a streamed response, whose body is a sequence
	// of events, carries it too.
	sessionHeader = "X-Session-Id"
	// sessionDigitRun is how many consecutive digits turn a value into something
	// that is indistinguishable from a phone, social-security, card or account
	// number. Below it, "run-2024" and "build.12345678" stay usable ids.
	sessionDigitRun = 9
)

// validateSessionID returns the session id to use, or an error explaining why the
// value was refused. An empty value means "no session" and is always valid, so a
// caller that never heard of the field is unaffected.
//
// The value is returned unchanged: there is nothing to normalize in an opaque
// string, and trimming it would silently merge two different ids.
func validateSessionID(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if n := utf8.RuneCountInString(raw); n > SessionIDMaxLen {
		return "", fmt.Errorf("session_id must be at most %d characters, got %d", SessionIDMaxLen, n)
	}
	// safeRequestID is the alphabet guard shared with request ids and
	// idempotency keys: ASCII letters, digits and . _ : - and nothing else, which
	// rules out spaces, tabs, newlines, NUL, quotes and every non-ASCII byte.
	if !safeRequestID(raw) {
		return "", fmt.Errorf(
			"session_id may only contain ASCII letters, digits and the characters . _ : - (no spaces, control characters or other punctuation)")
	}
	if !containsLetter(raw) {
		return "", fmt.Errorf(
			"session_id must contain at least one letter; a value of only digits and separators looks like a phone, card or account number")
	}
	if run := longestDigitRun(raw); run >= sessionDigitRun {
		return "", fmt.Errorf(
			"session_id must not contain %d or more consecutive digits; a run that long looks like a phone or account number",
			sessionDigitRun)
	}
	return raw, nil
}

// writeSessionHeader echoes a validated session id, if there is one. It is called
// before the response is written, and the value is safe by then: the alphabet
// check refused anything that could not be a header value. It is also called on
// the error paths that run after validation, so a failed request stays joinable
// to the run that produced it.
func writeSessionHeader(w http.ResponseWriter, sessionID string) {
	if sessionID == "" {
		return
	}
	w.Header().Set(sessionHeader, sessionID)
}

// sessionIDFrom resolves the session id of a request from both spellings.
//
// The JSON field is the documented form; the X-Session-Id request header is the
// one Tavily documents for /feedback ("the value you sent in the X-Session-Id
// header"), so a client that already sets it needs no body change. Both go
// through the same validation, and a request that carries two different values is
// refused instead of silently picking one: an audit trail built on a guess is
// worse than a 400.
func sessionIDFrom(r *http.Request, bodyValue string) (string, error) {
	fromBody, err := validateSessionID(bodyValue)
	if err != nil {
		return "", err
	}
	fromHeader, err := validateSessionID(r.Header.Get(sessionHeader))
	if err != nil {
		return "", err
	}
	switch {
	case fromBody == "":
		return fromHeader, nil
	case fromHeader == "" || fromHeader == fromBody:
		return fromBody, nil
	default:
		return "", fmt.Errorf("session_id and the %s header disagree; send one value", sessionHeader)
	}
}

// containsLetter reports whether s holds at least one ASCII letter.
func containsLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

// longestDigitRun returns the length of the longest run of digits in s.
func longestDigitRun(s string) int {
	longest, current := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			current++
			if current > longest {
				longest = current
			}
			continue
		}
		current = 0
	}
	return longest
}
