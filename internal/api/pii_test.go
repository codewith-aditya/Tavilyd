package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSearchBlocksPII(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search", map[string]any{"query": "email me at aditya@example.com"}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", res.status, res.body)
	}
	if got := res.header.Get("X-PII-Detected"); got != "EMAIL" {
		t.Fatalf("X-PII-Detected = %q, want EMAIL", got)
	}
	var body struct {
		Detail struct {
			Error string `json:"error"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if !strings.Contains(body.Detail.Error, "PII detected") || !strings.Contains(body.Detail.Error, "EMAIL") {
		t.Fatalf("error = %q, want a typed PII message", body.Detail.Error)
	}
}

func TestSearchPIICanBeTurnedOff(t *testing.T) {
	env := newTestEnv(t, map[string]string{"PII_BLOCK": "off"})
	res := env.post(t, "/search", map[string]any{"query": "email me at aditya@example.com"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 with PII_BLOCK=off (body %s)", res.status, res.body)
	}
}

func TestExtractBlocksPIIInQuery(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{
		"urls":  []string{env.htmlURL[0]},
		"query": "summarise this for 555-123-4567",
	}, testKey)
	if res.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", res.status, res.body)
	}
	if got := res.header.Get("X-PII-Detected"); got != "PHONE" {
		t.Fatalf("X-PII-Detected = %q, want PHONE", got)
	}
}
