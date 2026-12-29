package api

import "github.com/astralabs/tavilyd/internal/security"

// scanSearchResults labels (or, when INJECTION_BLOCK is on, drops) results whose
// snippet or raw content tries to steer the model. Invisible characters are removed
// either way: a zero-width instruction is not something a caller can act on, and
// leaving it in the body would hide it from the next reader too.
func (s *Server) scanSearchResults(results []SearchResult) []SearchResult {
	if s.cfg == nil || !s.cfg.InjectionScan || len(results) == 0 {
		return results
	}
	out := make([]SearchResult, 0, len(results))
	for _, r := range results {
		text := r.Content
		if r.RawContent != nil {
			text += " " + *r.RawContent
		}
		report, found := security.ScanInjection(text)
		if !found {
			out = append(out, r)
			continue
		}
		r.Content = security.RedactInjection(r.Content)
		if r.RawContent != nil {
			clean := security.RedactInjection(*r.RawContent)
			r.RawContent = &clean
		}
		r.Injection = &report
		if s.cfg.InjectionBlock {
			continue
		}
		out = append(out, r)
	}
	return out
}
