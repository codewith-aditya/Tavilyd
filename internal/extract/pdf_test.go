package extract

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/cache"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
)

// The on-disk fixture is buildPDF's output, checked byte for byte by
// TestPDFFixtureMatchesBuilder: the file is what an operator can open, the
// builder is what keeps it regenerable.
var (
	fixturePages = []string{
		"Alpha page one describes distributed search and extraction.",
		"Beta page two describes the PDF parsing tier and its cache.",
	}
	fixtureTitle = "Quarterly Systems Report"
)

// The fixture is base64 rather than raw bytes: the repository is checked out with
// core.autocrlf=true, and a CRLF rewrite would move every byte offset in the xref
// table. Base64 is text, so the checkout cannot corrupt it.
const pdfFixturePath = "testdata/two-page.pdf.b64"

// buildPDF assembles a well-formed PDF: a catalog, a page tree, one content
// stream per page, one Helvetica font and an optional /Info title. Every xref
// offset is computed from the bytes written so far, so the result is a real file
// the parser walks from header to %%EOF rather than something that only looks
// like one.
func buildPDF(pageTexts []string, title string) []byte {
	n := len(pageTexts)
	fontID := 3 + 2*n
	infoID := 4 + 2*n

	kids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		kids = append(kids, fmt.Sprintf("%d 0 R", 3+2*i))
	}

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	// offsets[id] is the byte offset of the object's "N 0 obj" line; index 0 is
	// the free-list head and stays zero.
	offsets := []int{0}
	writeObj := func(id int, body string) {
		for len(offsets) <= id {
			offsets = append(offsets, 0)
		}
		offsets[id] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n))
	for i, text := range pageTexts {
		pageID, contentID := 3+2*i, 4+2*i
		writeObj(pageID, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "+
				"/Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>", fontID, contentID))
		stream := fmt.Sprintf("BT /F1 24 Tf 72 700 Td (%s) Tj ET", escapePDFString(text))
		writeObj(contentID, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream))
	}
	writeObj(fontID, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	if title != "" {
		writeObj(infoID, fmt.Sprintf("<< /Title (%s) /Producer (tavilyd test fixture) >>", escapePDFString(title)))
	}

	startxref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for id := 1; id < len(offsets); id++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[id])
	}
	trailer := fmt.Sprintf("<< /Size %d /Root 1 0 R", len(offsets))
	if title != "" {
		trailer += fmt.Sprintf(" /Info %d 0 R", infoID)
	}
	fmt.Fprintf(&buf, "trailer\n%s >>\nstartxref\n%d\n%%%%EOF\n", trailer, startxref)
	return buf.Bytes()
}

func escapePDFString(s string) string {
	return strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(s)
}

func loadFixture(t *testing.T) []byte {
	t.Helper()
	encoded, err := os.ReadFile(pdfFixturePath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(encoded)), ""))
	if err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return b
}

func TestPDFFixtureMatchesBuilder(t *testing.T) {
	if got := loadFixture(t); !bytes.Equal(got, buildPDF(fixturePages, fixtureTitle)) {
		t.Fatal("testdata/two-page.pdf.b64 drifted from buildPDF; regenerate it instead of editing the file")
	}
}

func TestParsePDFPages(t *testing.T) {
	res, err := ParsePDF(bytes.NewReader(loadFixture(t)), Options{MaxPages: 200, MaxBytes: 20 << 20})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.PageCount != 2 || res.ParsedPages != 2 {
		t.Fatalf("pages = %d/%d, want 2/2", res.ParsedPages, res.PageCount)
	}
	if res.Truncated {
		t.Fatal("a two-page read must not report truncation")
	}
	if res.Title != fixtureTitle {
		t.Fatalf("title = %q, want %q", res.Title, fixtureTitle)
	}
	if len(res.Pages) != 2 {
		t.Fatalf("per-page text: got %d pages", len(res.Pages))
	}
	for i, want := range fixturePages {
		if res.Pages[i].Number != i+1 {
			t.Fatalf("page %d numbered %d", i, res.Pages[i].Number)
		}
		if !strings.Contains(res.Pages[i].Text, want) {
			t.Fatalf("page %d text = %q, want it to contain %q", i+1, res.Pages[i].Text, want)
		}
	}
	// Markdown is the raw_content body, so the page boundary has to survive.
	if !strings.Contains(res.Markdown, "## Page 1") || !strings.Contains(res.Markdown, "## Page 2") {
		t.Fatalf("markdown lost the page separators:\n%s", res.Markdown)
	}
	if strings.Index(res.Markdown, "Alpha") > strings.Index(res.Markdown, "Beta") {
		t.Fatal("markdown pages are out of order")
	}
	if !strings.Contains(res.Text, fixturePages[0]) || !strings.Contains(res.Text, fixturePages[1]) {
		t.Fatalf("text lost a page: %q", res.Text)
	}
	if strings.Contains(res.Text, "## Page") {
		t.Fatal("plain text must not carry the markdown headings")
	}
}

func TestParsePDFTitleFallsBackToFirstLine(t *testing.T) {
	doc := buildPDF([]string{"No metadata in this document.", "Second page."}, "")
	res, err := ParsePDF(bytes.NewReader(doc), Options{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Title != "No metadata in this document." {
		t.Fatalf("title = %q", res.Title)
	}
}

func TestParsePDFSinglePageHasNoHeading(t *testing.T) {
	res, err := ParsePDF(bytes.NewReader(buildPDF([]string{"Only page."}, "One pager")), Options{})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if strings.Contains(res.Markdown, "## Page") {
		t.Fatalf("single-page markdown should be the text alone: %q", res.Markdown)
	}
	if res.Markdown != res.Text {
		t.Fatalf("single-page markdown %q != text %q", res.Markdown, res.Text)
	}
}

func TestParsePDFMaxPages(t *testing.T) {
	doc := buildPDF([]string{"First page.", "Second page.", "Third page."}, "Three pages")

	res, err := ParsePDF(bytes.NewReader(doc), Options{MaxPages: 2})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.ParsedPages != 2 || res.PageCount != 3 {
		t.Fatalf("parsed %d of %d, want 2 of 3", res.ParsedPages, res.PageCount)
	}
	if !res.Truncated {
		t.Fatal("stopping at the page cap must report truncation")
	}
	if strings.Contains(res.Text, "Third page.") {
		t.Fatal("the page cap did not stop the read")
	}

	// 0 disables the cap: every page is read and nothing is truncated.
	all, err := ParsePDF(bytes.NewReader(doc), Options{MaxPages: 0})
	if err != nil {
		t.Fatalf("parse with cap disabled: %v", err)
	}
	if all.ParsedPages != 3 || all.Truncated {
		t.Fatalf("cap disabled: parsed %d pages, truncated=%v", all.ParsedPages, all.Truncated)
	}
}

func TestParsePDFRejectsMalformedInput(t *testing.T) {
	fixture := loadFixture(t)
	// A body that carries a real header and trailer but points its startxref past
	// the end of the file: this is the case the library reports by panicking, and
	// the boundary has to turn it into an error.
	badXref := []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Size 1 /Root 1 0 R >>\n" +
		"startxref\n999999\n%%EOF\n")

	cases := []struct {
		name     string
		body     []byte
		opts     Options
		wantIs   error
		wantText string
	}{
		{name: "empty", body: nil, wantIs: ErrNotPDF, wantText: "empty body"},
		{name: "html", body: []byte("<html><body>not a pdf</body></html>"), wantIs: ErrNotPDF, wantText: "signature"},
		{name: "header only", body: []byte("%PDF-1.4\n"), wantText: "pdf:"},
		{name: "truncated", body: fixture[:len(fixture)/2], wantText: "pdf:"},
		{name: "startxref past eof", body: badXref, wantText: "pdf:"},
		{name: "over byte cap", body: fixture, opts: Options{MaxBytes: 512}, wantIs: ErrPDFTooLarge, wantText: "bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParsePDF(bytes.NewReader(tc.body), tc.opts)
			if err == nil {
				t.Fatalf("expected an error, got %+v", res)
			}
			if res != nil {
				t.Fatalf("a failed parse must not return a result: %+v", res)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("error %v does not wrap %v", err, tc.wantIs)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q lacks %q", err, tc.wantText)
			}
		})
	}
}

func TestParsePDFNoText(t *testing.T) {
	// An empty content stream is what a scanned page looks like to the parser.
	_, err := ParsePDF(bytes.NewReader(buildPDF([]string{""}, "")), Options{})
	if !errors.Is(err, ErrPDFNoText) {
		t.Fatalf("expected ErrPDFNoText, got %v", err)
	}
}

func TestIsPDFResponse(t *testing.T) {
	magic := []byte("%PDF-1.7\nrest")
	html := []byte("<html><body>404 not found</body></html>")
	cases := []struct {
		name string
		url  string
		ct   string
		body []byte
		want bool
	}{
		{"declared pdf", "https://example.com/download", "application/pdf", magic, true},
		{"declared pdf with charset", "https://example.com/x", "application/pdf; charset=binary", html, true},
		{"pdf path and magic", "https://example.com/report.pdf", "text/plain", magic, true},
		{"pdf path without magic", "https://example.com/report.pdf", "text/html", html, false},
		{"octet stream and magic", "https://example.com/download?id=7", "application/octet-stream", magic, true},
		{"no content type and magic", "https://example.com/download", "", magic, true},
		{"html stays html", "https://example.com/index.html", "text/html", html, false},
		{"image is not a pdf", "https://example.com/pic.png", "image/png", []byte("\x89PNG\r\n"), false},
		{"lowercase path", "https://example.com/REPORT.PDF", "text/plain", magic, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPDFResponse(tc.url, tc.ct, tc.body); got != tc.want {
				t.Fatalf("isPDFResponse(%q, %q) = %v, want %v", tc.url, tc.ct, got, tc.want)
			}
		})
	}
}

// newPDFExtractor builds a real extractor whose guard refuses private addresses
// unless 127.0.0.1 is on the allowlist, which is the production posture.
func newPDFExtractor(t *testing.T) (*Extractor, *cache.Cache) {
	t.Helper()
	cfg := testConfig()
	cfg.PDFEnabled = true
	cfg.PDFMaxPages = 200
	cfg.PDFMaxBytes = 20 << 20
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := observability.NewMetrics()
	c, err := cache.New(cfg, log, metrics)
	if err != nil {
		t.Fatalf("cache: %v", err)
	}
	guard := security.NewGuard(false, 2*time.Second)
	if err := guard.SetAllowlist([]string{"127.0.0.1"}); err != nil {
		t.Fatalf("allowlist: %v", err)
	}
	e := NewExtractor(cfg, guard, c, context.Background(), log, metrics)
	t.Cleanup(func() {
		e.Close()
		_ = c.Close()
	})
	return e, c
}

func pdfServer(t *testing.T, body []byte, contentType string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchPagePDF(t *testing.T) {
	srv := pdfServer(t, loadFixture(t), "application/pdf")
	e, _ := newPDFExtractor(t)

	art, tier, err := e.FetchPage(context.Background(), srv.URL+"/report", "basic", false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if tier != 1 {
		t.Fatalf("tier = %d, want 1", tier)
	}
	if art.Title != fixtureTitle {
		t.Fatalf("title = %q", art.Title)
	}
	if !strings.Contains(art.Markdown, fixturePages[0]) || !strings.Contains(art.Markdown, fixturePages[1]) {
		t.Fatalf("markdown = %q", art.Markdown)
	}
	if art.Length != len(strings.TrimSpace(art.Markdown)) {
		t.Fatalf("length = %d, want %d", art.Length, len(strings.TrimSpace(art.Markdown)))
	}
	if art.Language != "" {
		t.Fatalf("language = %q, want empty for a PDF", art.Language)
	}

	// The page cache has to serve a PDF like any other page.
	cached, tier2, err := e.FetchPage(context.Background(), srv.URL+"/report", "basic", false)
	if err != nil {
		t.Fatalf("cached fetch: %v", err)
	}
	if tier2 != 0 {
		t.Fatalf("second fetch tier = %d, want 0 (cache)", tier2)
	}
	if cached.Markdown != art.Markdown || cached.Text != art.Text {
		t.Fatal("cached PDF article differs")
	}
}

func TestFetchPagePDFDetectedByMagic(t *testing.T) {
	// Served as octet-stream from a URL without a .pdf suffix: the signature is
	// the only signal, and it has to be enough.
	srv := pdfServer(t, loadFixture(t), "application/octet-stream")
	e, _ := newPDFExtractor(t)

	art, _, err := e.FetchPage(context.Background(), srv.URL+"/download", "basic", false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(art.Markdown, fixturePages[0]) {
		t.Fatalf("markdown = %q", art.Markdown)
	}
}

func TestFetchPagePDFFailureIsNotCachedAsSuccess(t *testing.T) {
	srv := pdfServer(t, []byte("this body is not a pdf at all"), "application/pdf")
	e, c := newPDFExtractor(t)
	url := srv.URL + "/broken.pdf"

	if _, _, err := e.FetchPage(context.Background(), url, "basic", false); err == nil {
		t.Fatal("expected a parse failure")
	}
	if _, ok := c.Get(context.Background(), cache.URLKey(url, "basic", "noimg", "test")); ok {
		t.Fatal("a parse failure was cached in the page cache")
	}

	// The second call is answered from the negative cache: still a failure, never
	// a success with empty content.
	_, _, err := e.FetchPage(context.Background(), url, "basic", false)
	if err == nil || !strings.Contains(err.Error(), "negative cache") {
		t.Fatalf("expected a negative cache hit, got %v", err)
	}
}

func TestFetchPagePDFDisabled(t *testing.T) {
	srv := pdfServer(t, loadFixture(t), "application/pdf")
	e, _ := newPDFExtractor(t)
	e.cfg.PDFEnabled = false

	_, _, err := e.FetchPage(context.Background(), srv.URL+"/report.pdf", "basic", false)
	if err == nil {
		t.Fatal("PDF_ENABLED=off must refuse a PDF")
	}
	if !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("error %v should be an unsupported type", err)
	}
	if !strings.Contains(err.Error(), "PDF_ENABLED=off") {
		t.Fatalf("error %q does not name the switch", err)
	}
}

func TestFetchPageHTMLUnchanged(t *testing.T) {
	srv := pdfServer(t, []byte(articleHTML), "text/html; charset=utf-8")
	e, _ := newPDFExtractor(t)

	art, tier, err := e.FetchPage(context.Background(), srv.URL+"/article.html", "basic", false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if tier != 1 {
		t.Fatalf("tier = %d", tier)
	}
	if !strings.Contains(art.Markdown, "Distributed systems") {
		t.Fatalf("html path broken: %q", art.Markdown)
	}
	if strings.Contains(art.Markdown, "## Page") {
		t.Fatal("the PDF renderer ran on an HTML page")
	}
}
