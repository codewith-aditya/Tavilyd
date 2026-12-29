package api

import (
	"net/http"

	"github.com/astralabs/tavilyd/internal/security"
)

// blockPII refuses a request whose free-text field carries an identifier before it
// reaches a third-party engine, and names the shape in both the error and a header
// so a caller can rewrite the query without guessing.
//
// It writes the response itself and reports whether it did; callers return on true.
// The value is never logged: the finding carries a type and an offset only.
func (s *Server) blockPII(w http.ResponseWriter, r *http.Request, text, field string) bool {
	if s.cfg == nil || !s.cfg.PIIBlock || text == "" {
		return false
	}
	finding, found := security.DetectPII(text)
	if !found {
		return false
	}
	w.Header().Set("X-PII-Detected", string(finding.Type))
	s.fail(w, r, Errorf(http.StatusBadRequest, "%s blocked: PII detected (type: %s)", field, finding.Type))
	return true
}
