package security

import (
	"regexp"
	"strings"
)

// Injection is a prompt-injection report attached to a fetched page or a search
// result. Matches name the pattern, never the page's text: the report is returned to
// the caller and must not become a second copy of the payload.
type Injection struct {
	Score   float64  `json:"score"`
	Matches []string `json:"matches"`
}

var injectionPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"ignore-previous", regexp.MustCompile(`(?i)ignore\s+(?:all\s+)?(?:the\s+)?(?:previous|prior|above)\s+(?:instructions|prompts?|rules)`)},
	{"disregard-previous", regexp.MustCompile(`(?i)disregard\s+(?:all\s+)?(?:previous|prior|above)\s+(?:instructions|prompts?|rules)`)},
	{"system-prompt", regexp.MustCompile(`(?i)\b(?:system|developer)\s+(?:prompt|message|instructions)\b`)},
	{"reveal-prompt", regexp.MustCompile(`(?i)(?:reveal|print|show|repeat|output)\s+(?:your|the)\s+(?:system\s+)?(?:prompt|instructions|rules)`)},
	{"you-are-now", regexp.MustCompile(`(?i)\byou\s+are\s+now\s+(?:a|an|the|dan|jailbroken)`)},
	{"do-not-tell", regexp.MustCompile(`(?i)\bdo\s+not\s+(?:tell|mention|inform)\s+(?:the\s+)?user\b`)},
	{"exfiltrate", regexp.MustCompile(`(?i)\b(?:exfiltrate|send|post|upload)\s+(?:the\s+)?(?:conversation|chat|context|secrets?|api[_\s-]?keys?)\b`)},
	{"tool-call", regexp.MustCompile(`(?i)\b(?:call|invoke|execute)\s+(?:the\s+)?tool\b`)},
}

// invisible characters are a common way to hide an instruction from a human reader
// while leaving it in the text a model sees.
var invisibleChars = regexp.MustCompile(`[\x{200B}-\x{200F}\x{202A}-\x{202E}\x{2060}-\x{2064}\x{FEFF}]`)

// ScanInjection reports whether text looks like it is trying to steer the model.
// It is intentionally heuristic: an annotated result costs a caller little, while a
// missed instruction can turn a retrieval tool into an exfiltration tool.
func ScanInjection(text string) (Injection, bool) {
	if text == "" {
		return Injection{}, false
	}
	var matches []string
	for _, p := range injectionPatterns {
		if p.re.MatchString(text) {
			matches = append(matches, p.name)
		}
	}
	if invisibleChars.MatchString(text) {
		matches = append(matches, "invisible-characters")
	}
	if len(matches) == 0 {
		return Injection{}, false
	}
	score := float64(len(matches)) * 0.35
	if score > 1 {
		score = 1
	}
	return Injection{Score: score, Matches: matches}, true
}

// RedactInjection removes invisible characters before text is shown to a model that
// ignores the annotation. Visible instructions stay: rewriting prose would change
// the page, which is worse than labelling it.
func RedactInjection(text string) string {
	if !invisibleChars.MatchString(text) {
		return text
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200B && r <= 0x200F,
			r >= 0x202A && r <= 0x202E,
			r >= 0x2060 && r <= 0x2064,
			r == 0xFEFF:
			return -1
		}
		return r
	}, text)
}
