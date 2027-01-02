package main

// The images tool is a thin proxy, so what is worth testing is that its published
// schema matches the API's limits, that the arguments are forwarded unchanged to
// POST /images, and that the API's JSON reaches the model verbatim.

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const imagesResponseBody = `{"queries":[{"query":"kubernetes logo","status":"success","images":[{"url":"https://upload.wikimedia.org/kubernetes.svg","thumbnail":"https://img.example/thumb.png","title":"Kubernetes logo","source_url":"https://commons.wikimedia.org/wiki/File:Kubernetes_logo.svg","source":"wikimedia.org","width":3840,"height":2160,"format":"SVG"}],"error":null}],"count":1,"request_id":"req-images","response_time":0.31}`

// findTool returns one tool definition from the published list.
func findTool(t *testing.T, name string) toolDef {
	t.Helper()
	for _, def := range tools {
		if def.Name == name {
			return def
		}
	}
	t.Fatalf("tool %q is not published", name)
	return toolDef{}
}

// prop returns a property object of a tool's input schema.
func prop(t *testing.T, def toolDef, name string) map[string]any {
	t.Helper()
	props, ok := def.InputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no properties", def.Name)
	}
	p, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("%s has no %q property", def.Name, name)
	}
	return p
}

func TestSearchImagesToolSchema(t *testing.T) {
	def := findTool(t, "tavily-search-images")

	required, ok := def.InputSchema["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "queries" {
		t.Fatalf("required = %#v, want [queries]", def.InputSchema["required"])
	}
	queries := prop(t, def, "queries")
	if queries["type"] != "array" {
		t.Fatalf("queries type = %v, want array", queries["type"])
	}
	if queries["minItems"] != 1 || queries["maxItems"] != imagesMaxQueries {
		t.Fatalf("queries bounds = %v/%v, want 1/%d", queries["minItems"], queries["maxItems"], imagesMaxQueries)
	}
	items, ok := queries["items"].(map[string]any)
	if !ok || items["type"] != "string" {
		t.Fatalf("queries items = %#v, want {type: string}", queries["items"])
	}
	maxImages := prop(t, def, "max_images")
	if maxImages["type"] != "integer" || maxImages["minimum"] != 1 || maxImages["maximum"] != imagesMaxImages {
		t.Fatalf("max_images = %#v, want an integer 1-%d", maxImages, imagesMaxImages)
	}
	timeRange := prop(t, def, "time_range")
	enum, ok := timeRange["enum"].([]string)
	if !ok || !reflect.DeepEqual(enum, []string{"day", "week", "month", "year"}) {
		t.Fatalf("time_range enum = %#v", timeRange["enum"])
	}
	days := prop(t, def, "days")
	if days["type"] != "integer" || days["minimum"] != 1 || days["maximum"] != 3650 {
		t.Fatalf("days = %#v, want an integer 1-3650", days)
	}
	if got := endpoints[def.Name]; got != "/images" {
		t.Fatalf("endpoint = %q, want /images", got)
	}
	if !strings.Contains(def.Description, "image") {
		t.Fatalf("description does not say what the tool returns: %q", def.Description)
	}
}

func TestSearchImagesForwardsToImagesEndpoint(t *testing.T) {
	e := newTestEnv(t)
	e.api.setResponse(http.StatusOK, imagesResponseBody)
	args := map[string]any{
		"queries":    []any{"kubernetes logo", "go gopher"},
		"max_images": float64(3),
		"time_range": "month",
		"days":       float64(10),
	}
	res := e.call(t, "tavily-search-images", args)
	if e.isError(t, res) {
		t.Fatalf("tool reported an error: %s", contentText(t, res))
	}
	call := e.api.lastCall()
	if call.path != "/images" {
		t.Fatalf("path = %q, want /images", call.path)
	}
	if !reflect.DeepEqual(call.body, args) {
		t.Fatalf("body = %#v, want the arguments unchanged %#v", call.body, args)
	}
	if call.auth != "Bearer test-api-key" {
		t.Fatalf("authorization = %q, want the configured key", call.auth)
	}
	// The content block is the API's own JSON, so the model reads the same
	// per-query statuses an HTTP client would.
	text := contentText(t, res)
	if text != imagesResponseBody {
		t.Fatalf("content = %q, want the API body verbatim", text)
	}
	var body struct {
		Queries []struct {
			Query  string `json:"query"`
			Status string `json:"status"`
			Images []struct {
				URL string `json:"url"`
			} `json:"images"`
		} `json:"queries"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("content is not JSON: %v", err)
	}
	if body.Count != 1 || len(body.Queries) != 1 || body.Queries[0].Status != "success" {
		t.Fatalf("decoded content = %+v", body)
	}
	if len(body.Queries[0].Images) != 1 || body.Queries[0].Images[0].URL == "" {
		t.Fatalf("image urls missing: %+v", body.Queries[0].Images)
	}
}

// TestSearchImagesSurfacesAllFailed502: the API's whole-call failure must reach
// the model as an error, not as an empty success.
func TestSearchImagesSurfacesAllFailed502(t *testing.T) {
	e := newTestEnv(t)
	e.api.setResponse(http.StatusBadGateway, `{"detail":{"error":"every image query failed: upstream down","request_id":"req-502"}}`)
	resp := e.srv.dispatch(rpcRequest{
		JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "tools/call",
		Params: json.RawMessage(`{"name":"tavily-search-images","arguments":{"queries":["kubernetes logo"]}}`),
	})
	res, ok := resp.Result.(map[string]any)
	if !ok {
		t.Fatalf("result = %#v", resp.Result)
	}
	if !resultIsError(t, res) {
		t.Fatalf("502 was not reported as an error: %s", contentText(t, res))
	}
	text := contentText(t, res)
	if !strings.Contains(text, "api status 502") || !strings.Contains(text, "every image query failed") {
		t.Fatalf("error text = %q, want the status and the API's reason", text)
	}
}
