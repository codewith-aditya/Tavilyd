package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
)

// Key management endpoints.
//
// Until now a customer's key was a line in an environment file: onboarding meant a
// restart, revoking a leaked key meant a restart, and there was nowhere to write
// down which key belonged to whom. These three endpoints fix that without turning
// the service into an identity provider:
//
//	POST   /keys           issue a key (plaintext returned exactly once)
//	GET    /keys           list every key, never a secret
//	DELETE /keys/{id}      revoke a key, keeping its usage history
//
// They are guarded by a separate credential, ADMIN_KEY, and they disappear
// entirely when it is unset. That is deliberate: an operator who has not opted in
// should not be reachable through an administrative surface at all, and the routes
// should 404 rather than 401 so a scanner learns nothing.

// createKeyRequest is the body of POST /keys.
type createKeyRequest struct {
	// Label is the only required field: it is how a human recognises the key in
	// a list. "acme-prod", "laptop", "langchain-test".
	Label string `json:"label"`
	// CreditLimit is reserved for the per-key quota override that ships with
	// billing. 0 keeps the service-wide limit.
	CreditLimit int64 `json:"credit_limit,omitempty"`
	// RateLimitRPS and RateLimitBurst give the key a token bucket of its own instead
	// of the service-wide RATE_LIMIT_RPS/RATE_LIMIT_BURST. 0 inherits, so a client
	// that does not know these fields keeps working unchanged.
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`
}

// keyView is one record as the API shows it. The secret is absent by
// construction: the store cannot reproduce it.
type keyView struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	CreatedAt   string `json:"created_at"`
	LastSeen    string `json:"last_seen,omitempty"`
	Revoked     bool   `json:"revoked,omitempty"`
	RevokedAt   string `json:"revoked_at,omitempty"`
	CreditLimit int64  `json:"credit_limit,omitempty"`
	// RateLimitRPS and RateLimitBurst are the key's own budget. They are omitted for
	// a key that inherits the service-wide values, so the field being present means
	// "this key is limited differently from the rest".
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`
}

// createKeyResponse is the single moment a plaintext key exists in a response.
type createKeyResponse struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Label     string `json:"label"`
	CreatedAt string `json:"created_at"`
	// RateLimitRPS and RateLimitBurst echo the override that was stored, so the
	// caller does not have to call GET /keys to know what it just bought.
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`
	// Note reminds the reader that the value is not recoverable. It costs one
	// field and saves a support conversation.
	Note string `json:"note"`
}

// adminAuthorized reports whether the request carries the administrative
// credential.
//
// Comparison goes through security.Authenticator so the same constant-time,
// hash-first comparison used for customer keys applies here; there is no reason
// for the admin path to be the weak one.
func (s *Server) adminAuthorized(r *http.Request) bool {
	if s.adminAuth == nil || !s.adminAuth.Enabled() {
		return false
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	return s.adminAuth.Check(token)
}

// keysEnabled reports whether the administrative surface is mounted at all.
func (s *Server) keysEnabled() bool {
	return s.keyStore != nil && s.adminAuth != nil && s.adminAuth.Enabled()
}

// HandleCreateKey implements POST /keys.
func (s *Server) HandleCreateKey(w http.ResponseWriter, r *http.Request) {
	if !s.keysEnabled() {
		// The route is only mounted when the surface is enabled, so reaching this
		// branch means the store was configured after startup. Keep the answer
		// indistinguishable from a missing route.
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	if !s.adminAuthorized(r) {
		writeError(w, r, ErrUnauthorized)
		return
	}

	var req createKeyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		writeError(w, r, Errorf(http.StatusBadRequest, "label is required"))
		return
	}
	if len([]rune(label)) > 64 {
		writeError(w, r, Errorf(http.StatusBadRequest, "label must be at most 64 characters"))
		return
	}
	if req.CreditLimit < 0 {
		writeError(w, r, Errorf(http.StatusBadRequest, "credit_limit must be >= 0"))
		return
	}
	// Validated here as well as in the store: a bad body must be a 400 even when the
	// key store happens to be down, and the message names the two fields a caller got
	// wrong instead of the whole record.
	limit := security.KeyRateLimit{RPS: req.RateLimitRPS, Burst: req.RateLimitBurst}
	if err := limit.Validate(); err != nil {
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", keyInvalidMessage(err)))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	token, rec, err := s.keyStore.CreateWithRateLimit(ctx, label, req.CreditLimit, limit)
	if err != nil {
		s.writeKeyStoreError(w, r, err)
		return
	}
	observability.FromContext(r.Context()).Info("api key issued",
		"key_id", rec.ID, "label", rec.Label, "rate_limit_rps", rec.RateLimitRPS,
		"rate_limit_burst", rec.RateLimitBurst, "admin", true)

	writeJSON(w, http.StatusCreated, createKeyResponse{
		ID:             rec.ID,
		Key:            token,
		Label:          rec.Label,
		CreatedAt:      rec.CreatedAt.Format(time.RFC3339),
		RateLimitRPS:   rec.RateLimitRPS,
		RateLimitBurst: rec.RateLimitBurst,
		Note:           "store this now: only its fingerprint is kept, so it cannot be shown again",
	})
}

// HandleListKeys implements GET /keys.
func (s *Server) HandleListKeys(w http.ResponseWriter, r *http.Request) {
	if !s.keysEnabled() {
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	if !s.adminAuthorized(r) {
		writeError(w, r, ErrUnauthorized)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	recs, err := s.keyStore.List(ctx)
	if err != nil {
		s.writeKeyStoreError(w, r, err)
		return
	}
	views := make([]keyView, 0, len(recs))
	for _, rec := range recs {
		view := keyView{
			ID:             rec.ID,
			Label:          rec.Label,
			CreatedAt:      rec.CreatedAt.Format(time.RFC3339),
			Revoked:        rec.Revoked,
			CreditLimit:    rec.CreditLimit,
			RateLimitRPS:   rec.RateLimitRPS,
			RateLimitBurst: rec.RateLimitBurst,
		}
		if !rec.LastSeen.IsZero() {
			view.LastSeen = rec.LastSeen.Format(time.RFC3339)
		}
		if !rec.RevokedAt.IsZero() {
			view.RevokedAt = rec.RevokedAt.Format(time.RFC3339)
		}
		views = append(views, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"keys":  views,
		"count": len(views),
	})
}

// HandleRevokeKey implements DELETE /keys/{id}.
func (s *Server) HandleRevokeKey(w http.ResponseWriter, r *http.Request) {
	if !s.keysEnabled() {
		writeError(w, r, Errorf(http.StatusNotFound, "Not found"))
		return
	}
	if !s.adminAuthorized(r) {
		writeError(w, r, ErrUnauthorized)
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, r, Errorf(http.StatusBadRequest, "key id is required"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	rec, err := s.keyStore.Revoke(ctx, id)
	if err != nil {
		s.writeKeyStoreError(w, r, err)
		return
	}
	observability.FromContext(r.Context()).Info("api key revoked",
		"key_id", rec.ID, "label", rec.Label, "admin", true)

	writeJSON(w, http.StatusOK, map[string]any{
		"id":         rec.ID,
		"label":      rec.Label,
		"revoked":    true,
		"revoked_at": rec.RevokedAt.Format(time.RFC3339),
	})
}

// writeKeyStoreError maps store failures onto the API envelope.
//
// Every case is decided by errors.Is on a sentinel, never by matching the text:
// a driver error is not a client error even when its wording looks like one
// ("tls: either ServerName or InsecureSkipVerify must be specified"), and echoing
// storage text back to a customer is how internal detail leaks.
//
// Invalid input is a 400, unknown id a 404, a full store a 409 (retrying will not
// help until something is revoked), an unreachable store a 503 (retrying might).
func (s *Server) writeKeyStoreError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, security.ErrKeyInvalid):
		writeError(w, r, Errorf(http.StatusBadRequest, "%s", keyInvalidMessage(err)))
	case errors.Is(err, security.ErrKeyNotFound):
		writeError(w, r, Errorf(http.StatusNotFound, "API key not found"))
	case errors.Is(err, security.ErrKeyStoreFull):
		writeError(w, r, Errorf(http.StatusConflict, "API key limit reached: revoke an unused key first"))
	case errors.Is(err, security.ErrKeyStoreUnavailable):
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "API key store unavailable"))
	default:
		// Anything else is ours, not the caller's: log the cause through the
		// envelope and answer with a fixed message.
		writeError(w, r, Errorf(http.StatusInternalServerError, "API key store error"))
	}
}

// keyInvalidMessage keeps the useful half of an ErrKeyInvalid ("label is
// required") without the sentinel prefix ("invalid api key request:").
func keyInvalidMessage(err error) string {
	msg := strings.TrimPrefix(err.Error(), security.ErrKeyInvalid.Error()+": ")
	if msg == "" || msg == err.Error() {
		return "invalid key request"
	}
	return msg
}
