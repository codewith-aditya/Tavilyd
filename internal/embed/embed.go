// Package embed turns text into vectors for the Exa facade's semantic layer.
//
// Two implementations live here on purpose:
//
//   - HashEmbedder is deterministic and dependency-free: it hashes the content
//     words of a text into 256 buckets and L2-normalizes the result, so it
//     produces a real, stable vector space - but a lexical one. "car" and
//     "automobile" land in different buckets and score 0, and a word that
//     appears in only one of two documents contributes nothing. It captures
//     overlap of words, not meaning, and that limitation is intentional: it is
//     the offline default, the embedder every test runs against, and the reason
//     the semantic layer keeps working with no embeddings endpoint configured.
//     Treat it as a weak ranking signal, never as a claim of semantic
//     understanding.
//   - HTTPEmbedder calls any OpenAI-compatible POST /v1/embeddings endpoint.
//     That is what produces actual semantics, and what EMBEDDINGS_URL selects.
//
// Neither implementation knows about storage or ranking: the index is in
// internal/vector and the hybrid blend is in internal/api/semantic.go.
package embed

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unicode"
)

// Embedder turns texts into vectors. All vectors returned by one Embed call, and
// across calls to the same Embedder, must share the same dimensionality.
type Embedder interface {
	// Embed returns one vector per input text, in input order.
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	// Dim is the vector width, or 0 when the embedder cannot know it before the
	// first call (a remote endpoint does not advertise it).
	Dim() int
	// Name identifies the embedder in logs and health output.
	Name() string
}

// HashDim is the width of a HashEmbedder vector.
const HashDim = 256

// maxTokenRunes bounds one token so a pasted base64 blob cannot dominate a
// vector by contributing thousands of runes to a single feature.
const maxTokenRunes = 32

// hashStopwords are dropped before hashing. In 256 buckets every token costs
// collision noise, and "the"/"and"/"of" carry none of the meaning that two
// documents can meaningfully share.
var hashStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "that": {}, "this": {}, "from": {},
	"are": {}, "was": {}, "were": {}, "but": {}, "not": {}, "you": {}, "its": {},
	"has": {}, "have": {}, "had": {}, "his": {}, "her": {}, "their": {}, "our": {},
	"they": {}, "them": {}, "then": {}, "than": {}, "there": {}, "here": {},
	"into": {}, "onto": {}, "over": {}, "under": {}, "about": {}, "after": {},
	"before": {}, "when": {}, "where": {}, "which": {}, "who": {}, "whom": {},
	"will": {}, "would": {}, "can": {}, "could": {}, "should": {}, "may": {},
	"might": {}, "must": {}, "all": {}, "any": {}, "some": {}, "more": {},
	"most": {}, "other": {}, "such": {}, "only": {}, "own": {}, "same": {},
	"too": {}, "very": {}, "just": {}, "also": {}, "how": {}, "what": {},
	"why": {}, "while": {}, "a": {}, "an": {}, "of": {}, "to": {},
	"in": {}, "on": {}, "at": {}, "by": {}, "as": {}, "is": {}, "it": {},
	"be": {}, "if": {}, "or": {}, "we": {}, "do": {}, "does": {}, "did": {},
}

// HashEmbedder is a deterministic hashed bag-of-words embedder. It needs no
// network and no state, so offline deployments and tests get a working (if
// shallow) semantic layer. See the package comment for the honest limitation.
type HashEmbedder struct{}

// NewHashEmbedder returns the offline embedder.
func NewHashEmbedder() *HashEmbedder { return &HashEmbedder{} }

// Embed implements Embedder. It is pure: the same text always yields the same
// vector, which is what makes the index reproducible across replicas.
func (h *HashEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = hashVector(t, HashDim)
	}
	return out, nil
}

// Dim implements Embedder.
func (h *HashEmbedder) Dim() int { return HashDim }

// Name implements Embedder.
func (h *HashEmbedder) Name() string { return fmt.Sprintf("hash-%d", HashDim) }

// hashVector hashes the words of text into dim buckets and L2-normalizes the
// result, so a cosine comparison is a dot product.
//
// Only single words are hashed, with sublinear term frequency. Word pairs were
// tried and dropped: two documents of a dozen words already produce enough
// collisions in 256 buckets to swamp the signal from one shared word, and
// bigrams double the feature count for very little semantics.
func hashVector(text string, dim int) []float32 {
	vec := make([]float32, dim)
	// Count in first-seen order: summing float32 in map order would follow Go's
	// randomised iteration, and the vector has to be reproducible.
	var order []string
	counts := make(map[string]int)
	for _, tok := range hashTokens(text) {
		if _, seen := counts[tok]; !seen {
			order = append(order, tok)
		}
		counts[tok]++
	}
	for _, tok := range order {
		// Sublinear: a word repeated ten times is not ten times as important.
		addHashFeature(vec, tok, 1+math.Log(float64(counts[tok])))
	}
	return normalize(vec)
}

// addHashFeature adds one feature to the vector with signed feature hashing. The
// sign comes from a high bit of the hash, so two unrelated words that collide on
// the same bucket cancel out on average instead of always adding up - an
// unsigned scheme makes every pair of documents look slightly similar.
func addHashFeature(vec []float32, feature string, weight float64) {
	if len(vec) == 0 {
		return
	}
	h := fnv1a64(feature)
	idx := int(h % uint64(len(vec)))
	sign := 1.0
	if h&(1<<63) != 0 {
		sign = -1
	}
	vec[idx] += float32(sign * weight)
}

// hashTokens lowercases text and splits it into content words of two or more
// runes. Single characters are dropped: they collide heavily and carry almost no
// signal.
func hashTokens(text string) []string {
	var (
		out []string
		cur []rune
	)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	flush := func() {
		if len(cur) >= 2 {
			tok := string(cur)
			if _, stop := hashStopwords[tok]; !stop {
				out = append(out, tok)
			}
		}
		cur = cur[:0]
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if len(cur) < maxTokenRunes {
				cur = append(cur, unicode.ToLower(r))
			}
			continue
		}
		flush()
	}
	flush()
	return out
}

// normalize scales vec to unit length. A zero vector stays zero: an empty text
// has no direction, and returning NaN would poison every later comparison.
func normalize(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 {
		return vec
	}
	inv := 1 / math.Sqrt(sum)
	for i := range vec {
		vec[i] = float32(float64(vec[i]) * inv)
	}
	return vec
}

// fnv1a64 is FNV-1a over the UTF-8 bytes. It is inlined instead of using
// hash/fnv so hashing a line of text allocates nothing.
func fnv1a64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}
