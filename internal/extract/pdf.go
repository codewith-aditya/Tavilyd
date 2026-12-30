package extract

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

var (
	// ErrNotPDF means the body does not carry a PDF signature at all.
	ErrNotPDF = errors.New("not a pdf")
	// ErrPDFTooLarge means the document exceeded PDF_MAX_BYTES.
	ErrPDFTooLarge = errors.New("pdf exceeds size limit")
	// ErrPDFNoText means the document parsed but holds no text: a scan, or a
	// page whose content streams are images. Reporting it is better than
	// answering 200 with an empty raw_content.
	ErrPDFNoText = errors.New("pdf has no extractable text")
)

const (
	// defaultPDFMaxBytes mirrors the PDF_MAX_BYTES default. config cannot name
	// this constant without an import cycle, so the literal lives in both
	// places and Options.MaxBytes <= 0 keeps working for hand-built configs.
	defaultPDFMaxBytes = 20 << 20
	// pdfPageCeiling bounds the page walk even when the configured cap is
	// disabled: the count comes from the file, and a hostile /Count must not
	// become a loop that outlives the request.
	pdfPageCeiling = 5000
	// pdfTextCap bounds the text one document may produce. The cap is on the
	// output, not the input: a content stream can inflate far past the bytes
	// that carried it.
	pdfTextCap = 2 << 20
	// pdfTitleRunes keeps a title a label. A PDF without /Info /Title falls back
	// to the first line, which can be a whole paragraph.
	pdfTitleRunes = 200
)

// PDFOptions bounds one parse.
type PDFOptions struct {
	// MaxPages caps how many pages are read; 0 reads every page.
	MaxPages int
	// MaxBytes caps the input size; 0 uses the PDF_MAX_BYTES default.
	MaxBytes int
}

// Options is the name ParsePDF's signature uses for PDFOptions; both spell the
// same type, so a caller can pick either.
type Options = PDFOptions

// PDFPage is the extracted text of one page, numbered from 1.
type PDFPage struct {
	Number int
	Text   string
}

// PDFResult is what one document yielded.
type PDFResult struct {
	// Title is /Info /Title when the producer set one, else the first non-empty
	// line of the text.
	Title string
	// PageCount is the number of pages the document declares.
	PageCount int
	// ParsedPages is how many pages ended up in Pages.
	ParsedPages int
	// Pages holds the text per page, in document order.
	Pages []PDFPage
	// Text is the whole document as plain text, pages joined by a blank line.
	Text string
	// Markdown is Text with a heading per page, so a reader can tell where a
	// paragraph came from without a second request.
	Markdown string
	// Truncated reports that MaxPages, the page ceiling or the text cap stopped
	// the parse before the last page.
	Truncated bool
}

// ParsePDF extracts the text of a PDF document.
//
// The reader is consumed once and capped at MaxBytes: pdf parsing needs random
// access, and an uncapped copy of a hostile body is the cheapest way to lose
// the process. MaxPages bounds the page walk, and a document with more pages
// reports Truncated instead of an error, because the pages that were read are
// still a usable answer.
func ParsePDF(r io.Reader, opts Options) (*PDFResult, error) {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultPDFMaxBytes
	}
	if r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrNotPDF)
	}
	// One byte past the cap tells "exactly full" apart from "too large"; a
	// silently truncated PDF would only surface later as a confusing parse error.
	data, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read pdf: %w", err)
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrPDFTooLarge, maxBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty body", ErrNotPDF)
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: missing %%PDF- signature", ErrNotPDF)
	}
	return parsePDFBytes(data, opts)
}

// parsePDFBytes walks a signature-checked document.
//
// The library reports malformed input by panicking out of its lexer and filter
// code, so the boundary to it owns the recover: a page tree, an xref offset or
// a filter name are all attacker-controlled integers and names. The bounds that
// keep a well-formed file from hurting us are enforced explicitly above and
// below (size cap, page ceiling, text cap) - the recover is only the last line,
// not the mechanism.
func parsePDFBytes(data []byte, opts Options) (res *PDFResult, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			res, err = nil, fmt.Errorf("pdf: malformed document: %v", rec)
		}
	}()

	doc, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("pdf: %w", err)
	}
	pageCount := doc.NumPage()
	if pageCount <= 0 {
		return nil, fmt.Errorf("pdf: document declares %d pages", pageCount)
	}

	limit := pageCount
	truncated := false
	if limit > pdfPageCeiling {
		limit = pdfPageCeiling
		truncated = true
	}
	if opts.MaxPages > 0 && opts.MaxPages < limit {
		limit = opts.MaxPages
		truncated = true
	}

	// Preallocate a page or two at most: limit is attacker-controlled, and the
	// slice grows only as pages actually arrive.
	pages := make([]PDFPage, 0, min(limit, 8))
	budget := pdfTextCap
	var firstPageErr error
	for n := 1; n <= limit; n++ {
		if budget <= 0 {
			truncated = true
			break
		}
		page := doc.Page(n)
		if page.V.IsNull() {
			// The page tree promised more pages than it holds; what was read so
			// far is still the document.
			truncated = true
			break
		}
		text, perr := page.GetPlainText(nil)
		if perr != nil {
			// One unreadable page must not discard a readable document. The
			// first error is reported only when nothing at all could be read.
			if firstPageErr == nil {
				firstPageErr = fmt.Errorf("pdf: page %d: %w", n, perr)
			}
			continue
		}
		text = normalizePDFText(text)
		if len(text) > budget {
			text = truncatePDFText(text, budget)
			truncated = true
		}
		budget -= len(text)
		pages = append(pages, PDFPage{Number: n, Text: text})
	}

	text := pdfText(pages)
	if strings.TrimSpace(text) == "" {
		if firstPageErr != nil {
			return nil, firstPageErr
		}
		return nil, fmt.Errorf("%w: %d page(s) read", ErrPDFNoText, len(pages))
	}
	title := strings.TrimSpace(doc.Trailer().Key("Info").Key("Title").Text())
	if title == "" {
		title = firstPDFLine(text)
	}
	return &PDFResult{
		Title:       title,
		PageCount:   pageCount,
		ParsedPages: len(pages),
		Pages:       pages,
		Text:        text,
		Markdown:    pdfMarkdown(pages),
		Truncated:   truncated,
	}, nil
}

// isPDFResponse reports whether a fetched body must be parsed as a PDF instead
// of being handed to readability.
//
// The declared type wins when it says application/pdf. Otherwise the %PDF-
// signature decides, because servers routinely label a PDF
// application/octet-stream or send no type at all. A .pdf path alone never
// counts: error pages and login walls live at .pdf URLs too, and those must keep
// going through the HTML path.
func isPDFResponse(rawURL, contentType string, body []byte) bool {
	switch pdfMediaType(contentType) {
	case "application/pdf", "application/x-pdf":
		return true
	}
	if !bytes.HasPrefix(body, []byte("%PDF-")) {
		return false
	}
	switch pdfMediaType(contentType) {
	case "", "application/octet-stream", "binary/octet-stream",
		"application/download", "application/force-download":
		return true
	}
	return hasPDFPath(rawURL)
}

func pdfMediaType(contentType string) string {
	mt, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

func hasPDFPath(rawURL string) bool {
	p := rawURL
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		p = u.Path
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(p)), ".pdf")
}

// parsePDFArticle turns a fetched PDF body into the same Article an HTML page
// produces, so /extract, /crawl and the search pipeline need no special case.
func (e *Extractor) parsePDFArticle(page *Page) (*Article, error) {
	if page == nil {
		return nil, fmt.Errorf("%w: empty body", ErrNotPDF)
	}
	if !e.cfg.PDFEnabled {
		return nil, fmt.Errorf("%w: pdf extraction is disabled (PDF_ENABLED=off)", ErrUnsupportedType)
	}
	res, err := ParsePDF(bytes.NewReader(page.Body), Options{
		MaxPages: e.cfg.PDFMaxPages,
		MaxBytes: int(e.cfg.PDFMaxBytes),
	})
	if err != nil {
		return nil, err
	}
	// A PDF declares no language; guessing from the text would label a
	// bilingual document wrong, so Language stays empty for "unknown".
	art := &Article{
		Title:    res.Title,
		Text:     res.Text,
		Markdown: res.Markdown,
	}
	art.Length = len(strings.TrimSpace(art.Markdown))
	return art, nil
}

// pdfText joins the pages that produced text. Empty pages are skipped here but
// keep their heading in the Markdown: a blank page is still a page number a
// reader may be looking for.
func pdfText(pages []PDFPage) string {
	parts := make([]string, 0, len(pages))
	for _, p := range pages {
		if p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// pdfMarkdown renders one heading per page. A single-page document gets no
// heading: a separator that separates nothing is noise in raw_content.
func pdfMarkdown(pages []PDFPage) string {
	if len(pages) == 1 {
		return pages[0].Text
	}
	var b strings.Builder
	for i, p := range pages {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "## Page %d\n\n", p.Number)
		b.WriteString(p.Text)
	}
	return strings.TrimSpace(b.String())
}

// normalizePDFText makes extracted text safe to embed in Markdown.
func normalizePDFText(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	// Content streams carry C0 control bytes wherever a glyph had no mapping;
	// they would otherwise land inside raw_content and break JSON consumers.
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
	// One text-positioning operator often equals one line, so the raw stream
	// arrives double-spaced; collapse the runs while keeping paragraphs apart.
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// truncatePDFText cuts on a rune boundary so the Markdown stays valid UTF-8.
func truncatePDFText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

// firstPDFLine is the title fallback: the first line that carries something.
func firstPDFLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return truncatePDFText(line, pdfTitleRunes)
		}
	}
	return ""
}
