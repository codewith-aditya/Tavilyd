package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pdfFixture decodes the same two-page document the extract package tests use:
// one fixture keeps the end-to-end assertion honest.
func pdfFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "extract", "testdata", "two-page.pdf.b64"))
	if err != nil {
		t.Fatalf("read pdf fixture: %v", err)
	}
	b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatalf("decode pdf fixture: %v", err)
	}
	return b
}

// TestExtractPDF serves a real PDF from an httptest server on 127.0.0.1 and runs
// it through the whole path: SSRF guard, HTTP tier, PDF parser, handler.
func TestExtractPDF(t *testing.T) {
	doc := pdfFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(doc)
	}))
	defer srv.Close()

	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{"urls": []string{srv.URL + "/report.pdf"}}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if len(out.FailedResults) != 0 {
		t.Fatalf("failed_results = %+v", out.FailedResults)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %d, want 1: %s", len(out.Results), res.body)
	}
	if !strings.Contains(out.Results[0].RawContent, "Beta page two describes the PDF parsing tier") {
		t.Fatalf("raw_content lost the pdf text: %q", out.Results[0].RawContent)
	}
	// The default format is markdown, so the page separator survives into
	// raw_content and a chunker can still tell the pages apart.
	if !strings.Contains(out.Results[0].RawContent, "## Page 2") {
		t.Fatalf("raw_content lost the page separator: %q", out.Results[0].RawContent)
	}
}

func TestExtractPDFFormatText(t *testing.T) {
	doc := pdfFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(doc)
	}))
	defer srv.Close()

	env := newTestEnv(t, nil)
	res := env.post(t, "/extract", map[string]any{
		"urls": []string{srv.URL + "/text.pdf"}, "format": "text",
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}
	var out ExtractResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %d, want 1: %s", len(out.Results), res.body)
	}
	content := out.Results[0].RawContent
	if !strings.Contains(content, "Alpha page one describes distributed search") {
		t.Fatalf("text format lost the pdf text: %q", content)
	}
	if strings.Contains(content, "## Page") {
		t.Fatalf("format=text must not carry the markdown headings: %q", content)
	}
}
