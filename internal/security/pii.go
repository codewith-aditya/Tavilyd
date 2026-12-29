// Package security: outbound PII detection.
//
// A search API is an egress channel: whatever a caller types leaves the box as a
// query against third-party engines. That makes "email me at a@b.com" a data leak,
// not a search. Tavily blocks such queries with a typed error and so does this
// scanner; the config switch is PII_BLOCK (default on) with PII_BLOCK=off for a
// deliberately open deployment.
//
// Detection is pattern based on purpose: it catches the shapes a person types,
// not every possible identifier. A false positive costs the caller one rewritten
// query; a false negative ships PII to an engine. The asymmetry decides the
// trade-off, but the patterns are still conservative enough not to fire on a year
// or a price.
package security

import "regexp"

// PIIType is the kind of identifier found in a query.
type PIIType string

const (
	PIIEmail      PIIType = "EMAIL"
	PIIPhone      PIIType = "PHONE"
	PIICreditCard PIIType = "CREDIT_CARD"
	PIISSN        PIIType = "SSN"
	PIIIBAN       PIIType = "IBAN"
)

// PIIFinding is one detection. It deliberately carries no sample: the point is to
// keep the value out of logs, and a "sample" field would put it back.
type PIIFinding struct {
	Type   PIIType
	Offset int
}

var (
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reSSN   = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	reIBAN  = regexp.MustCompile(`\b[A-Z]{2}\d{2}[A-Z0-9]{11,30}\b`)
	// A phone number is only interesting with separators or a leading +; a bare
	// run of digits is usually an ID, a version or a year.
	rePhone = regexp.MustCompile(`\+?\d[\d\s().\-]{6,18}\d`)
	reCard  = regexp.MustCompile(`\b(?:[0-9][ -]?){12,18}[0-9]\b`)
)

// DetectPII returns the first finding, if any. Order is stable so a response names
// the most specific shape: an email that also looks like a card is an EMAIL.
func DetectPII(text string) (PIIFinding, bool) {
	if text == "" {
		return PIIFinding{}, false
	}
	if m := reEmail.FindStringIndex(text); m != nil {
		return PIIFinding{Type: PIIEmail, Offset: m[0]}, true
	}
	if m := reSSN.FindStringIndex(text); m != nil {
		return PIIFinding{Type: PIISSN, Offset: m[0]}, true
	}
	if m := reIBAN.FindStringIndex(text); m != nil {
		return PIIFinding{Type: PIIIBAN, Offset: m[0]}, true
	}
	var cards [][2]int
	for _, m := range reCard.FindAllStringIndex(text, -1) {
		cards = append(cards, [2]int{m[0], m[1]})
		if luhnValid(text[m[0]:m[1]]) {
			return PIIFinding{Type: PIICreditCard, Offset: m[0]}, true
		}
	}
	for _, m := range rePhone.FindAllStringIndex(text, -1) {
		digits := digitsIn(text[m[0]:m[1]])
		// Ten to thirteen digits is a phone; a longer run is a card-like number
		// (order id, timestamp) and must not be reported as a phone number.
		if digits < 10 || digits > 13 {
			continue
		}
		if overlapsAny(m[0], m[1], cards) {
			continue
		}
		return PIIFinding{Type: PIIPhone, Offset: m[0]}, true
	}
	return PIIFinding{}, false
}

func digitsIn(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

func overlapsAny(start, end int, spans [][2]int) bool {
	for _, s := range spans {
		if start < s[1] && end > s[0] {
			return true
		}
	}
	return false
}

// luhnValid keeps the card pattern from firing on order numbers and timestamps.
func luhnValid(raw string) bool {
	sum, double := 0, false
	for i := len(raw) - 1; i >= 0; i-- {
		c := raw[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
