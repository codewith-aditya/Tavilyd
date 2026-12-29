package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// sseEvent is one parsed server-sent event.
type sseEvent struct {
	name string
	data map[string]any
}

// parseSSE reads the event/data pairs the stream writes. It is deliberately
// strict: an unparsable data line fails the test instead of being skipped, because
// a client that cannot parse one event would lose the whole response.
func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var events []sseEvent
	var name string
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var data map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &data); err != nil {
				t.Fatalf("event %q data is not JSON: %v", name, err)
			}
			events = append(events, sseEvent{name: name, data: data})
		}
	}
	return events
}

func streamBody(query string, extra map[string]any) map[string]any {
	body := map[string]any{"query": query, "max_results": 3, "stream": true}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestSearchStreamEmitsDiscoveryThenResults(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", streamBody("kubernetes readiness probe", nil), testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.status)
	}
	if ct := res.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	events := parseSSE(t, string(res.body))
	var names []string
	for _, ev := range events {
		names = append(names, ev.name)
	}
	want := []string{"meta", "stage", "stage", "done"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", names, want)
	}
	if events[0].data["request_id"] == "" {
		t.Fatal("meta event has no request_id")
	}
	if events[1].data["stage"] != "discovery" || events[2].data["stage"] != "results" {
		t.Fatalf("stage order = %v, %v", events[1].data["stage"], events[2].data["stage"])
	}
	discovery := events[1].data["results"].([]any)
	results := events[2].data["results"].([]any)
	if len(discovery) == 0 || len(results) == 0 {
		t.Fatalf("expected results in both stages, got %d and %d", len(discovery), len(results))
	}
	done, _ := events[3].data["response"].(map[string]any)
	if done == nil || done["request_id"] == "" {
		t.Fatal("done event carries no response")
	}
	if got := done["results"].([]any); len(got) != len(results) {
		t.Fatalf("done results = %d, stage results = %d", len(got), len(results))
	}
	if events[3].data["timing"] == "" {
		t.Fatal("done event has no timing header")
	}
}

func TestSearchStreamCacheHitSkipsDiscovery(t *testing.T) {
	env := newTestEnv(t, nil)
	first := env.post(t, "/search", map[string]any{"query": "go pipelines", "max_results": 3}, testKey)
	if first.status != http.StatusOK {
		t.Fatalf("warm-up status = %d", first.status)
	}

	res := env.post(t, "/search", streamBody("go pipelines", nil), testKey)
	events := parseSSE(t, string(res.body))
	var names []string
	for _, ev := range events {
		names = append(names, ev.name)
	}
	if strings.Join(names, ",") != "meta,stage,done" {
		t.Fatalf("cached events = %v, want meta,stage,done", names)
	}
	if events[1].data["cached"] != true {
		t.Fatalf("stage cached = %v, want true", events[1].data["cached"])
	}
	if events[2].data["cached"] != true {
		t.Fatalf("done cached = %v, want true", events[2].data["cached"])
	}
}

func TestSearchStreamAnswerUnavailableIsReported(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", streamBody("go pipelines", map[string]any{"include_answer": true}), testKey)
	events := parseSSE(t, string(res.body))
	var answer map[string]any
	for _, ev := range events {
		if ev.name == "answer" {
			answer = ev.data
		}
	}
	if answer == nil {
		t.Fatal("include_answer without an LLM should emit an answer event")
	}
	if answer["status"] != "unavailable" {
		t.Fatalf("answer status = %v, want unavailable", answer["status"])
	}
}

func TestSearchStreamUpstreamFailureIsAnEvent(t *testing.T) {
	// A dead discovery endpoint makes runSearch fail after the stream has started;
	// the client must get an error event, not a truncated body.
	env := newTestEnv(t, map[string]string{"SEARXNG_URL": "http://127.0.0.1:1"})
	res := env.post(t, "/search", streamBody("anything", nil), testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers are already sent)", res.status)
	}
	events := parseSSE(t, string(res.body))
	if len(events) == 0 || events[len(events)-1].name != "error" {
		t.Fatalf("last event = %v, want error", events)
	}
	if events[len(events)-1].data["error"] == "" {
		t.Fatal("error event has no message")
	}
}

func TestSearchStreamEmptyResultsStillCloses(t *testing.T) {
	env := newTestEnv(t, nil)
	// An impossible include_domains leaves discovery empty without tripping the
	// max_results=0 validation, so the stream still has to close cleanly.
	res := env.post(t, "/search", streamBody("x", map[string]any{"include_domains": []string{"no-such-domain.invalid"}}), testKey)
	events := parseSSE(t, string(res.body))
	if len(events) == 0 || events[len(events)-1].name != "done" {
		t.Fatalf("events = %v, want a done event", events)
	}
	done, _ := events[len(events)-1].data["response"].(map[string]any)
	if done == nil {
		t.Fatal("done carries no response")
	}
	if got := done["results"].([]any); len(got) != 0 {
		t.Fatalf("results = %d, want 0", len(got))
	}
}

func TestSearchWithoutStreamStaysJSON(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", map[string]any{"query": "go pipelines", "max_results": 2}, testKey)
	if !strings.HasPrefix(res.header.Get("Content-Type"), "application/json") {
		t.Fatalf("Content-Type = %q, want JSON", res.header.Get("Content-Type"))
	}
	if strings.Contains(string(res.body), "event:") {
		t.Fatal("non-streaming response contains SSE frames")
	}
}
