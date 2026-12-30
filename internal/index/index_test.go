package index

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// discardLog keeps test output readable; the package only logs corruption
// warnings, and the tests that care about one build their own buffer.
func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testLogger(buf *bytes.Buffer) *slog.Logger {
	if buf == nil {
		return discardLog()
	}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// openIndex opens (or reopens) an index at path with test-friendly defaults.
func openIndex(t *testing.T, path string, maxDocs int, log *slog.Logger) *Index {
	t.Helper()
	if log == nil {
		log = discardLog()
	}
	idx, err := New(Options{Path: path, MaxDocs: maxDocs, Logger: log})
	if err != nil {
		t.Fatalf("New(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return idx
}

// tempPath is a fresh gob path inside the test's own directory.
func tempPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "index.gob")
}

func mustAdd(t *testing.T, idx *Index, docs ...Document) {
	t.Helper()
	if err := idx.Add(docs...); err != nil {
		t.Fatalf("Add: %v", err)
	}
}

// bm25Corpus is built so the rare term can only win through IDF: the frequent
// term appears in both documents and is repeated in the first one.
func bm25Corpus() []Document {
	return []Document{
		{
			URL:   "https://a.example/search",
			Title: "Search basics",
			Text:  "search search search engine discovery extraction ranking",
		},
		{
			URL:   "https://b.example/quokka",
			Title: "Quokka",
			Text:  "search quokka island marsupial",
		},
	}
}

func TestSearchRanksRareTermFirst(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx, bm25Corpus()...)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "rare term alone",
			query: "quokka",
			want:  []string{"https://b.example/quokka"},
		},
		{
			name:  "rare term outranks the repeated common term",
			query: "search quokka",
			want:  []string{"https://b.example/quokka", "https://a.example/search"},
		},
		{
			name:  "common term still matches both",
			query: "search",
			want:  []string{"https://a.example/search", "https://b.example/quokka"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits := idx.Search(tc.query, 10)
			got := make([]string, len(hits))
			for i, hit := range hits {
				got[i] = hit.URL
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("Search(%q) order = %v, want %v", tc.query, got, tc.want)
			}
			for _, hit := range hits {
				if hit.Score <= 0 {
					t.Fatalf("Search(%q) returned a non-positive score %v", tc.query, hit.Score)
				}
			}
		})
	}
}

func TestSearchRespectsLimitAndOrdering(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	var docs []Document
	for i := 0; i < 5; i++ {
		docs = append(docs, Document{
			URL:   fmt.Sprintf("https://doc%d.example/page", i),
			Title: fmt.Sprintf("Document %d", i),
			Text:  strings.Repeat("shared ", i+1) + "filler",
		})
	}
	mustAdd(t, idx, docs...)

	all := idx.Search("shared", 10)
	if len(all) != 5 {
		t.Fatalf("Search returned %d hits, want 5", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].Score < all[i].Score {
			t.Fatalf("hits are not ordered by score: %v then %v", all[i-1].Score, all[i].Score)
		}
	}
	if got := idx.Search("shared", 2); len(got) != 2 {
		t.Fatalf("limit 2 returned %d hits", len(got))
	}
	if got := idx.Search("shared", 0); got != nil {
		t.Fatalf("limit 0 returned %v, want nil", got)
	}
}

func TestSearchIgnoresCasePunctuationAndStopwords(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx, Document{
		URL:   "https://docs.example/probes",
		Title: "Kubernetes readiness probes",
		Text:  "A readiness probe tells the kubelet when a container can take traffic.",
	})

	for _, query := range []string{"probes", "PROBES", "Probes!", "readiness-probe", "the kubelet"} {
		if hits := idx.Search(query, 10); len(hits) != 1 {
			t.Fatalf("Search(%q) returned %d hits, want 1", query, len(hits))
		}
	}
	for _, query := range []string{"", "   ", "the of and to", "!!!"} {
		if hits := idx.Search(query, 10); len(hits) != 0 {
			t.Fatalf("Search(%q) returned %d hits, want 0", query, len(hits))
		}
	}
}

func TestAddReplacesExistingDocument(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx, Document{
		URL:   "https://www.example.com/post/?utm_source=newsletter",
		Title: "First version",
		Text:  "aardvark",
	})
	mustAdd(t, idx, Document{
		URL:   "https://example.com/post",
		Title: "Second version",
		Text:  "bandicoot",
	})

	if got := idx.Stats().Docs; got != 1 {
		t.Fatalf("Stats().Docs = %d, want 1: an equivalent URL must replace, not duplicate", got)
	}
	if hits := idx.Search("aardvark", 10); len(hits) != 0 {
		t.Fatalf("old text is still searchable: %v", hits)
	}
	hits := idx.Search("bandicoot", 10)
	if len(hits) != 1 {
		t.Fatalf("new text returned %d hits, want 1", len(hits))
	}
	if hits[0].Title != "Second version" {
		t.Fatalf("Title = %q, want the replacement", hits[0].Title)
	}
	if hits[0].Hash == "" {
		t.Fatal("Add did not derive a content hash")
	}
	if hits[0].Domain != "example.com" {
		t.Fatalf("Domain = %q, want example.com", hits[0].Domain)
	}
}

func TestAddRejectsUnusableDocumentAtomically(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	err := idx.Add(
		Document{URL: "https://ok.example/page", Text: "indexed"},
		Document{URL: "not a url", Text: "rejected"},
	)
	if err == nil {
		t.Fatal("Add accepted a document without an absolute URL")
	}
	if got := idx.Stats().Docs; got != 0 {
		t.Fatalf("Stats().Docs = %d after a failed batch, want 0", got)
	}
}

func TestRemove(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx,
		Document{URL: "https://example.com/a", Text: "alpha"},
		Document{URL: "https://example.com/b", Text: "beta"},
	)

	// Removing through an equivalent URL proves the index keys on the canonical
	// form rather than the exact string a caller happened to store.
	if !idx.Remove("https://www.example.com/a/?utm_campaign=x") {
		t.Fatal("Remove did not find the document through an equivalent URL")
	}
	if hits := idx.Search("alpha", 10); len(hits) != 0 {
		t.Fatalf("removed document is still searchable: %v", hits)
	}
	if hits := idx.Search("beta", 10); len(hits) != 1 {
		t.Fatalf("removing one document removed another: %d hits", len(hits))
	}
	if idx.Remove("https://example.com/a") {
		t.Fatal("Remove reported success for a document that is gone")
	}
	if got := idx.Stats().Docs; got != 1 {
		t.Fatalf("Stats().Docs = %d, want 1", got)
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	path := tempPath(t)
	idx := openIndex(t, path, 0, nil)
	mustAdd(t, idx,
		Document{URL: "https://one.example/a", Title: "Alpha", Text: "aardvark search"},
		Document{URL: "https://two.example/b", Title: "Beta", Text: "bandicoot search"},
	)
	if err := idx.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("directory holds %v, want only %s: the temporary file must be renamed", names, filepath.Base(path))
	}

	reopened := openIndex(t, path, 0, nil)
	stats := reopened.Stats()
	if stats.Docs != 2 || stats.Terms == 0 || stats.Domains != 2 {
		t.Fatalf("reloaded Stats = %+v, want 2 docs, terms > 0, 2 domains", stats)
	}
	if stats.Path != path {
		t.Fatalf("Stats().Path = %q, want %q", stats.Path, path)
	}
	if got := reopened.Domains(); strings.Join(got, ",") != "one.example,two.example" {
		t.Fatalf("Domains() = %v", got)
	}
	hits := reopened.Search("bandicoot", 10)
	if len(hits) != 1 || hits[0].URL != "https://two.example/b" || hits[0].Title != "Beta" || hits[0].Hash == "" {
		t.Fatalf("reloaded Search = %+v, want the saved document", hits)
	}
}

func TestNewRecoversFromCorruptFile(t *testing.T) {
	path := tempPath(t)
	if err := os.WriteFile(path, []byte("this is not gob"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	idx, err := New(Options{Path: path, Logger: testLogger(&logs)})
	if err != nil {
		t.Fatalf("New failed on a corrupt file: %v", err)
	}
	if got := idx.Stats().Docs; got != 0 {
		t.Fatalf("Stats().Docs = %d, want an empty index", got)
	}
	if !strings.Contains(logs.String(), "unreadable") {
		t.Fatalf("no warning about the corrupt file, log was %q", logs.String())
	}
	// A recovered index has to be usable, or the operator has no way to re-seed.
	mustAdd(t, idx, Document{URL: "https://example.com/a", Text: "recovered"})
	if err := idx.Save(); err != nil {
		t.Fatalf("Save after recovery: %v", err)
	}
	if hits := openIndex(t, path, 0, nil).Search("recovered", 10); len(hits) != 1 {
		t.Fatalf("re-seeded file did not survive a reopen: %v", hits)
	}
}

func TestNewRejectsUnknownSnapshotVersion(t *testing.T) {
	path := tempPath(t)
	if err := writeSnapshot(path, snapshot{Version: snapshotVersion + 1, Docs: []Document{{URL: "https://x.example/", Text: "x"}}}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	idx, err := New(Options{Path: path, Logger: testLogger(&logs)})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := idx.Stats().Docs; got != 0 {
		t.Fatalf("Stats().Docs = %d, want 0 for an unknown version", got)
	}
	if !strings.Contains(logs.String(), "version") {
		t.Fatalf("no warning about the version, log was %q", logs.String())
	}
}

func TestNewRejectsDirectoryPath(t *testing.T) {
	dir := t.TempDir()
	if _, err := New(Options{Path: dir, Logger: discardLog()}); err == nil {
		t.Fatal("New accepted a directory as the index file")
	}
}

func TestNewRejectsNegativeMaxDocs(t *testing.T) {
	if _, err := New(Options{MaxDocs: -1, Logger: discardLog()}); err == nil {
		t.Fatal("New accepted a negative MaxDocs")
	}
}

func TestMaxDocsEvictsOldestFetched(t *testing.T) {
	idx := openIndex(t, tempPath(t), 3, nil)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		mustAdd(t, idx, Document{
			URL:       fmt.Sprintf("https://d%d.example/page", i),
			Title:     fmt.Sprintf("Doc %d", i),
			Text:      fmt.Sprintf("token%d", i),
			FetchedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}

	if got := idx.Stats().Docs; got != 3 {
		t.Fatalf("Stats().Docs = %d, want the MaxDocs cap of 3", got)
	}
	for i := 0; i < 2; i++ {
		if hits := idx.Search(fmt.Sprintf("token%d", i), 10); len(hits) != 0 {
			t.Fatalf("token%d is still indexed, want it evicted as the oldest", i)
		}
	}
	for i := 2; i < 5; i++ {
		if hits := idx.Search(fmt.Sprintf("token%d", i), 10); len(hits) != 1 {
			t.Fatalf("token%d returned %d hits, want 1", i, len(hits))
		}
	}
	if got := idx.Domains(); len(got) != 3 {
		t.Fatalf("Domains() = %v, want the three surviving domains", got)
	}
}

func TestLoadHonoursMaxDocs(t *testing.T) {
	path := tempPath(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	docs := make([]Document, 0, 4)
	for i := 0; i < 4; i++ {
		docs = append(docs, Document{
			URL:       fmt.Sprintf("https://d%d.example/page", i),
			Text:      fmt.Sprintf("token%d", i),
			FetchedAt: base.Add(time.Duration(i) * time.Minute),
		})
	}
	if err := writeSnapshot(path, snapshot{Version: snapshotVersion, Docs: docs}); err != nil {
		t.Fatal(err)
	}

	idx := openIndex(t, path, 2, nil)
	if got := idx.Stats().Docs; got != 2 {
		t.Fatalf("Stats().Docs = %d, want the lowered cap of 2", got)
	}
	if hits := idx.Search("token0", 10); len(hits) != 0 {
		t.Fatalf("the oldest document survived the reload: %v", hits)
	}
	if hits := idx.Search("token3", 10); len(hits) != 1 {
		t.Fatalf("the newest document did not survive the reload: %v", hits)
	}
}

func TestStatsAndDomains(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx,
		Document{URL: "https://www.example.com/a", Title: "Alpha", Text: "aardvark"},
		Document{URL: "https://docs.example.com/b", Title: "Beta", Text: "bandicoot"},
		Document{URL: "https://example.com/c", Title: "Gamma", Text: "aardvark"},
	)
	stats := idx.Stats()
	if stats.Docs != 3 || stats.Domains != 2 || stats.Terms == 0 || stats.Bytes <= 0 || stats.Path == "" {
		t.Fatalf("Stats = %+v, want 3 docs, 2 domains, terms/bytes/path set", stats)
	}
	if got := strings.Join(idx.Domains(), ","); got != "docs.example.com,example.com" {
		t.Fatalf("Domains() = %q, want the www alias folded into example.com", got)
	}
}

func TestTextIsTruncated(t *testing.T) {
	idx := openIndex(t, tempPath(t), 0, nil)
	mustAdd(t, idx, Document{
		URL:  "https://example.com/long",
		Text: strings.Repeat("filler ", maxTextRunes) + "needle",
	})
	if hits := idx.Search("needle", 10); len(hits) != 0 {
		t.Fatalf("text past the stored limit is searchable: %v", hits)
	}
	hits := idx.Search("filler", 10)
	if len(hits) != 1 {
		t.Fatalf("Search(filler) = %v", hits)
	}
	if got := len([]rune(hits[0].Text)); got > maxTextRunes {
		t.Fatalf("stored text is %d runes, want <= %d", got, maxTextRunes)
	}
}

func TestMemoryOnlyIndexSavesNothing(t *testing.T) {
	idx, err := New(Options{Logger: discardLog()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mustAdd(t, idx, Document{URL: "https://example.com/a", Text: "memory"})
	if err := idx.Close(); err != nil {
		t.Fatalf("Close on a memory-only index: %v", err)
	}
	if got := idx.Stats().Path; got != "" {
		t.Fatalf("Stats().Path = %q, want empty", got)
	}
}

func TestClosePersists(t *testing.T) {
	path := tempPath(t)
	idx, err := New(Options{Path: path, Logger: discardLog()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mustAdd(t, idx, Document{URL: "https://example.com/a", Text: "persisted on close"})
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if hits := openIndex(t, path, 0, nil).Search("persisted", 10); len(hits) != 1 {
		t.Fatalf("Close did not persist the document: %v", hits)
	}
}

func TestConcurrentUse(t *testing.T) {
	idx := openIndex(t, tempPath(t), 1000, nil)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				url := fmt.Sprintf("https://w%d.example/%d", w, n)
				if err := idx.Add(Document{URL: url, Text: fmt.Sprintf("shared w%d n%d", w, n)}); err != nil {
					t.Errorf("Add: %v", err)
					return
				}
				_ = idx.Search("shared", 5)
				_ = idx.Stats()
				_ = idx.Domains()
				if n%5 == 0 {
					idx.Remove(url)
				}
			}
		}(w)
	}
	wg.Wait()
	if got := idx.Stats().Docs; got == 0 || got > 160 {
		t.Fatalf("Stats().Docs = %d after concurrent use", got)
	}
}
