package index

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxTermRunes drops "terms" that are really identifiers: a page with an inlined
// base64 blob or a 200-character tracking URL would otherwise create posting
// keys that are never queried and are stored in the gob file forever.
const maxTermRunes = 40

// stopwords are dropped from documents and queries alike. The list is English,
// which is the language this index is aimed at; another language simply keeps
// its function words, and BM25's IDF already discounts those.
var stopwords = map[string]struct{}{
	"a": {}, "about": {}, "after": {}, "all": {}, "also": {}, "am": {}, "an": {},
	"and": {}, "any": {}, "are": {}, "as": {}, "at": {}, "be": {}, "because": {},
	"been": {}, "before": {}, "being": {}, "both": {}, "but": {}, "by": {}, "can": {},
	"could": {}, "did": {}, "do": {}, "does": {}, "doing": {}, "down": {}, "during": {},
	"each": {}, "few": {}, "for": {}, "from": {}, "further": {}, "had": {}, "has": {},
	"have": {}, "having": {}, "he": {}, "her": {}, "here": {}, "hers": {}, "herself": {},
	"him": {}, "himself": {}, "his": {}, "how": {}, "i": {}, "if": {}, "in": {},
	"into": {}, "is": {}, "it": {}, "its": {}, "itself": {}, "just": {}, "me": {},
	"more": {}, "most": {}, "my": {}, "myself": {}, "no": {}, "nor": {}, "not": {},
	"now": {}, "of": {}, "off": {}, "on": {}, "once": {}, "only": {}, "or": {},
	"other": {}, "our": {}, "ours": {}, "ourselves": {}, "out": {}, "over": {},
	"own": {}, "same": {}, "she": {}, "should": {}, "so": {}, "some": {}, "such": {},
	"than": {}, "that": {}, "the": {}, "their": {}, "theirs": {}, "them": {},
	"themselves": {}, "then": {}, "there": {}, "these": {}, "they": {}, "this": {},
	"those": {}, "through": {}, "to": {}, "too": {}, "under": {}, "until": {}, "up": {},
	"very": {}, "was": {}, "we": {}, "were": {}, "what": {}, "when": {}, "where": {},
	"which": {}, "while": {}, "who": {}, "whom": {}, "why": {}, "will": {}, "with": {},
	"would": {}, "you": {}, "your": {}, "yours": {}, "yourself": {}, "yourselves": {},
}

// tokenize splits text into lowercase terms.
//
// A term is a run of letters, digits and combining marks, so "Café" stays one
// term, "state-of-the-art" becomes two after stopwords, and "搜索引擎" stays one
// run. Marks are kept because Devanagari and vowel-pointed Arabic spell one word
// with several code points. Apostrophes separate, which turns "don't" into "don"
// once the stray "t" is dropped by the single-rune rule.
//
// A single rune is dropped unless it is a digit: "a" and the "t" of "don't" are
// noise, while the "1" of "top 1" is a real filter.
func tokenize(text string) []string {
	if text == "" {
		return nil
	}
	var (
		out []string
		buf strings.Builder
	)
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tok := buf.String()
		buf.Reset()
		if keepTerm(tok) {
			out = append(out, tok)
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			buf.WriteRune(unicode.ToLower(r))
			continue
		}
		flush()
	}
	flush()
	return out
}

// keepTerm applies the length and stopword rules to one lowercased run.
func keepTerm(tok string) bool {
	if _, stop := stopwords[tok]; stop {
		return false
	}
	count := utf8.RuneCountInString(tok)
	if count > maxTermRunes {
		return false
	}
	if count >= 2 {
		return true
	}
	// One rune: only a digit carries signal.
	r, _ := utf8.DecodeRuneInString(tok)
	return unicode.IsDigit(r)
}
