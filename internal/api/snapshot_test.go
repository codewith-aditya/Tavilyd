package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func today() string { return time.Now().UTC().Format("20060102") }

func TestSearchSnapshotReplaysCapturedPayload(t *testing.T) {
	env := newTestEnv(t, nil)
	live := env.post(t, "/search", map[string]any{"query": "go pipelines"}, testKey)
	if live.status != http.StatusOK {
		t.Fatalf("capture status = %d", live.status)
	}
	var captured SearchResponse
	if err := json.Unmarshal(live.body, &captured); err != nil {
		t.Fatalf("capture body: %v", err)
	}
	if len(captured.Results) == 0 {
		t.Fatal("capture returned no results to replay")
	}
	// Remove the live discovery path: a snapshot that still needs it would fail.
	env.searx.Close()

	res := env.post(t, "/search", map[string]any{
		"query":        "go pipelines",
		"search_depth": "snapshot",
		"snapshot_id":  today(),
		"max_results":  10,
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("snapshot status = %d (body %s)", res.status, res.body)
	}
	if got := res.header.Get("X-Snapshot"); got != today() {
		t.Fatalf("X-Snapshot = %q, want %q", got, today())
	}
	var replay SearchResponse
	if err := json.Unmarshal(res.body, &replay); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if replay.SnapshotID != today() {
		t.Fatalf("snapshot_id = %q, want %q", replay.SnapshotID, today())
	}
	if len(replay.Results) != len(captured.Results) {
		t.Fatalf("replayed %d results, captured %d", len(replay.Results), len(captured.Results))
	}
	if replay.Results[0].URL != captured.Results[0].URL {
		t.Fatalf("first URL = %q, want %q", replay.Results[0].URL, captured.Results[0].URL)
	}
}

func TestSearchSnapshotMissingDateIs404(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", map[string]any{
		"query":        "never captured",
		"search_depth": "snapshot",
		"snapshot_id":  "20000101",
	}, testKey)
	if res.status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", res.status, res.body)
	}
}

func TestSearchSnapshotValidation(t *testing.T) {
	env := newTestEnv(t, nil)
	cases := []map[string]any{
		{"query": "x", "search_depth": "snapshot"},
		{"query": "x", "snapshot_id": today()},
		{"query": "x", "search_depth": "snapshot", "snapshot_id": "2026-01-01"},
		{"query": "x", "search_depth": "snapshot", "snapshot_id": today(), "stream": true},
	}
	for _, body := range cases {
		res := env.post(t, "/search", body, testKey)
		if res.status != http.StatusBadRequest {
			t.Fatalf("body %v: status = %d, want 400 (%s)", body, res.status, res.body)
		}
	}
}

func TestExtractSnapshotServesOnlyCachedPages(t *testing.T) {
	env := newTestEnv(t, nil)
	// Warm the page cache through a normal extraction.
	live := env.post(t, "/extract", map[string]any{"urls": []string{env.htmlURL[0]}}, testKey)
	if live.status != http.StatusOK {
		t.Fatalf("warm status = %d", live.status)
	}
	var warm ExtractResponse
	if err := json.Unmarshal(live.body, &warm); err != nil || len(warm.Results) != 1 {
		t.Fatalf("warm body: %v results=%d", err, len(warm.Results))
	}

	res := env.post(t, "/extract", map[string]any{
		"urls":          []string{env.htmlURL[0]},
		"extract_depth": "snapshot",
		"snapshot_id":   today(),
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("snapshot status = %d (%s)", res.status, res.body)
	}
	var body ExtractResponse
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if len(body.Results) != 1 || body.Results[0].URL != env.htmlURL[0] {
		t.Fatalf("results = %+v, want the cached page", body.Results)
	}
	if body.SnapshotID != today() {
		t.Fatalf("snapshot_id = %q", body.SnapshotID)
	}
}

func TestExtractSnapshotRefusesNewerAndUncachedPages(t *testing.T) {
	env := newTestEnv(t, nil)
	if warm := env.post(t, "/extract", map[string]any{"urls": []string{env.htmlURL[0]}}, testKey); warm.status != http.StatusOK {
		t.Fatalf("warm status = %d", warm.status)
	}

	// A snapshot day before the page was fetched must not see it.
	old := env.post(t, "/extract", map[string]any{
		"urls":          []string{env.htmlURL[0]},
		"extract_depth": "snapshot",
		"snapshot_id":   "20000101",
	}, testKey)
	var oldBody ExtractResponse
	if err := json.Unmarshal(old.body, &oldBody); err != nil {
		t.Fatalf("body: %v", err)
	}
	if len(oldBody.Results) != 0 || len(oldBody.FailedResults) != 1 {
		t.Fatalf("old snapshot results=%d failed=%d, want 0/1", len(oldBody.Results), len(oldBody.FailedResults))
	}

	// A page never fetched is a failure, never a live fetch.
	missing := env.post(t, "/extract", map[string]any{
		"urls":          []string{env.site.URL + "/not-cached"},
		"extract_depth": "snapshot",
		"snapshot_id":   today(),
	}, testKey)
	var missingBody ExtractResponse
	if err := json.Unmarshal(missing.body, &missingBody); err != nil {
		t.Fatalf("body: %v", err)
	}
	if len(missingBody.Results) != 0 || len(missingBody.FailedResults) != 1 {
		t.Fatalf("missing results=%d failed=%d, want 0/1", len(missingBody.Results), len(missingBody.FailedResults))
	}
}
