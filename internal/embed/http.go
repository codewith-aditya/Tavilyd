package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// httpBatch is the number of inputs per request. OpenAI-compatible servers
	// accept thousands, but small batches keep one slow document from delaying
	// its neighbours and keep request bodies in the KB range.
	httpBatch = 32
	// httpTimeout bounds one embeddings call. The semantic layer is an
	// enhancement: when the endpoint is slow the caller falls back to keyword
	// ordering instead of waiting on it.
	httpTimeout = 10 * time.Second
	// maxResponseBytes caps what we read from the endpoint. A full batch of 32
	// 3072-dimension floats is ~800 KB of JSON; 8 MiB leaves room and still
	// refuses a runaway response.
	maxResponseBytes = 8 << 20
)

// HTTPEmbedder calls an OpenAI-compatible embeddings endpoint.
type HTTPEmbedder struct {
	endpoint string
	model    string
	apiKey   string
	client   *http.Client
	// dim is written by Embed and read by Dim, so it has to be atomic: one
	// server serves many requests.
	dim atomic.Int64
}

// NewHTTPEmbedder builds an embedder for baseURL. The base may be a host, a
// "/v1" base or the full "/v1/embeddings" path; OpenAI-compatible deployments
// document all three.
func NewHTTPEmbedder(baseURL, model, apiKey string) *HTTPEmbedder {
	return &HTTPEmbedder{
		endpoint: embeddingsEndpoint(baseURL),
		model:    strings.TrimSpace(model),
		apiKey:   strings.TrimSpace(apiKey),
		client:   &http.Client{Timeout: httpTimeout},
	}
}

// embeddingsEndpoint normalizes EMBEDDINGS_URL into a full embeddings path.
func embeddingsEndpoint(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	switch {
	case strings.HasSuffix(b, "/v1/embeddings"):
		return b
	case strings.HasSuffix(b, "/v1"):
		return b + "/embeddings"
	default:
		return b + "/v1/embeddings"
	}
}

type embeddingsRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingsResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Embed implements Embedder, splitting the input into batches of httpBatch.
func (h *HTTPEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += httpBatch {
		end := min(start+httpBatch, len(texts))
		vecs, err := h.embedBatch(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

func (h *HTTPEmbedder) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := json.Marshal(embeddingsRequest{Model: h.model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("embeddings %s: encode: %w", h.endpoint, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embeddings %s: request: %w", h.endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if h.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.apiKey)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embeddings %s: %w", h.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("embeddings %s: read: %w", h.endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings %s: status %d: %s", h.endpoint, resp.StatusCode, clip(string(payload), 200))
	}
	var parsed embeddingsResponse
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, fmt.Errorf("embeddings %s: decode: %w", h.endpoint, err)
	}
	// Some gateways answer 200 with an error object; treat it as a failure
	// instead of returning an empty vector list that silently kills ranking.
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("embeddings %s: %s", h.endpoint, clip(parsed.Error.Message, 200))
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings %s: got %d vectors for %d inputs", h.endpoint, len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	dim := 0
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= len(texts) {
			return nil, fmt.Errorf("embeddings %s: result index %d out of range", h.endpoint, d.Index)
		}
		if len(d.Embedding) == 0 {
			return nil, fmt.Errorf("embeddings %s: empty vector for input %d", h.endpoint, d.Index)
		}
		if dim == 0 {
			dim = len(d.Embedding)
		} else if len(d.Embedding) != dim {
			return nil, fmt.Errorf("embeddings %s: mixed vector widths %d and %d", h.endpoint, dim, len(d.Embedding))
		}
		out[d.Index] = d.Embedding
	}
	h.dim.Store(int64(dim))
	return out, nil
}

// Dim reports the width of the last successful response. An OpenAI-compatible
// endpoint does not advertise its dimension, so this is 0 until the first Embed
// call - callers that need a width before then must not assume one.
func (h *HTTPEmbedder) Dim() int { return int(h.dim.Load()) }

// Name implements Embedder.
func (h *HTTPEmbedder) Name() string { return "http:" + h.model }

// clip shortens s to n bytes on a rune boundary for error messages.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// utf8Start reports whether b starts a UTF-8 rune.
func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
