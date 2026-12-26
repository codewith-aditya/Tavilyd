package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/astralabs/tavilyd/internal/llm"
)

// fakeLLM is a minimal OpenAI-compatible endpoint that counts how often it is
// asked to write an answer.
func fakeLLM(t *testing.T, answer string, calls *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": answer}}},
			"usage":   map[string]any{"total_tokens": 42},
		})
	}))
}

// attachLLM wires a real client (pointed at a fake server) into the test server.
func attachLLM(t *testing.T, env *testEnv, baseURL string) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client, err := llm.New(env.srv.cfg, log)
	if err != nil {
		t.Fatalf("llm client: %v", err)
	}
	env.srv.llm = client
}

// The answer is part of the cached payload, so the second identical query must
// not pay for a second LLM call. This is the cost bug the feature existed for.
func TestAnswerIsCachedWithTheSearchPayload(t *testing.T) {
	var calls int32
	llmSrv := fakeLLM(t, "A readiness probe gates traffic until the container can serve it.", &calls)
	defer llmSrv.Close()

	env := newTestEnv(t, map[string]string{
		"LLM_BASE_URL":       llmSrv.URL,
		"LLM_API_KEY":        "test",
		"LLM_MODEL":          "test-model",
		"LLM_ANSWER_TIMEOUT": "3s",
		"CACHE_TTL":          "5m",
	})
	attachLLM(t, env, llmSrv.URL)

	payload := map[string]any{"query": "what is a readiness probe", "max_results": 2, "include_answer": true}
	first := env.post(t, "/search", payload, testKey)
	if first.status != http.StatusOK {
		t.Fatalf("first search: %d %s", first.status, first.body)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("LLM calls after first search = %d, want 1", n)
	}

	second := env.post(t, "/search", payload, testKey)
	if second.status != http.StatusOK {
		t.Fatalf("second search: %d %s", second.status, second.body)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("LLM calls after cache hit = %d, want 1 (the answer must be cached)", n)
	}

	var body struct {
		Answer *string `json:"answer"`
	}
	if err := json.Unmarshal(second.body, &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, second.body)
	}
	if body.Answer == nil || !strings.Contains(*body.Answer, "readiness probe") {
		t.Fatalf("cached answer missing: %s", second.body)
	}
}

// Without a configured LLM the parameter is honoured as "unavailable" rather
// than silently returning null with no explanation.
func TestAnswerUnavailableIsReported(t *testing.T) {
	env := newTestEnv(t, nil) // no LLM wired
	res := env.post(t, "/search", map[string]any{
		"query": "kubernetes probes", "max_results": 2, "include_answer": true,
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("search: %d %s", res.status, res.body)
	}
	if got := res.header.Get("X-Answer-Status"); got != "unavailable" {
		t.Fatalf("X-Answer-Status = %q, want unavailable", got)
	}
	var body struct {
		Answer *string `json:"answer"`
	}
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Answer != nil {
		t.Fatalf("answer = %q, want null", *body.Answer)
	}
}

// A caller that did not ask for an answer must never be charged for one.
func TestAnswerNotGeneratedUnlessRequested(t *testing.T) {
	var calls int32
	llmSrv := fakeLLM(t, "should never be used", &calls)
	defer llmSrv.Close()

	env := newTestEnv(t, map[string]string{
		"LLM_BASE_URL":       llmSrv.URL,
		"LLM_API_KEY":        "test",
		"LLM_MODEL":          "test-model",
		"LLM_ANSWER_TIMEOUT": "3s",
	})
	attachLLM(t, env, llmSrv.URL)

	res := env.post(t, "/search", map[string]any{"query": "no answer please", "max_results": 2}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("search: %d %s", res.status, res.body)
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("LLM was called %d times without include_answer", n)
	}
	if got := res.header.Get("X-Answer-Status"); got != "" {
		t.Fatalf("X-Answer-Status = %q, want empty", got)
	}
}

// Different queries are different cache entries, so each pays for its own answer.
func TestAnswerGeneratedPerDistinctQuery(t *testing.T) {
	var calls int32
	llmSrv := fakeLLM(t, "answer", &calls)
	defer llmSrv.Close()

	env := newTestEnv(t, map[string]string{
		"LLM_BASE_URL":       llmSrv.URL,
		"LLM_API_KEY":        "test",
		"LLM_MODEL":          "test-model",
		"LLM_ANSWER_TIMEOUT": "3s",
		"CACHE_TTL":          "5m",
	})
	attachLLM(t, env, llmSrv.URL)

	for _, q := range []string{"alpha question one", "beta question two"} {
		res := env.post(t, "/search", map[string]any{
			"query": q, "max_results": 2, "include_answer": true,
		}, testKey)
		if res.status != http.StatusOK {
			t.Fatalf("search %q: %d %s", q, res.status, res.body)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("LLM calls = %d, want 2 (one per distinct query)", n)
	}
}
