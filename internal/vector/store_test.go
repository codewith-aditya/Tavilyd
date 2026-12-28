package vector

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

// fakeClock drives TTL tests without sleeping.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestStore(maxDocs int, ttl time.Duration, clk *fakeClock) *MemoryStore {
	return NewMemoryStore(Config{MaxDocs: maxDocs, TTL: ttl, Now: clk.now})
}

func TestMemoryStorePutGetLen(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestStore(10, time.Hour, clk)

	if s.Len() != 0 {
		t.Fatalf("new store Len() = %d", s.Len())
	}
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); ok {
		t.Fatal("Get on an empty store reported a hit")
	}
	meta := map[string]string{"url": "https://a.test/", "title": "A"}
	if err := s.Put(ctx, "url:https://a.test/", []float32{3, 0, 0}, meta); err != nil {
		t.Fatal(err)
	}
	if s.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", s.Len())
	}
	vec, gotMeta, ok := s.Get(ctx, "url:https://a.test/")
	if !ok {
		t.Fatal("Get missed a stored entry")
	}
	// Stored vectors are normalized, so 3,0,0 becomes 1,0,0.
	if math.Abs(float64(vec[0])-1) > 1e-6 {
		t.Fatalf("vector not normalized: %v", vec)
	}
	if gotMeta["title"] != "A" || gotMeta["url"] != "https://a.test/" {
		t.Fatalf("meta = %v", gotMeta)
	}

	// Callers must not be able to reach into the stored data.
	vec[0] = 42
	gotMeta["title"] = "mutated"
	vec2, meta2, _ := s.Get(ctx, "url:https://a.test/")
	if vec2[0] == 42 || meta2["title"] == "mutated" {
		t.Fatal("Get returned aliased storage")
	}

	// Same id overwrites in place.
	if err := s.Put(ctx, "url:https://a.test/", []float32{0, 1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if s.Len() != 1 {
		t.Fatalf("overwrite changed Len() to %d", s.Len())
	}
}

func TestMemoryStoreSearchOrderAndTieBreak(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestStore(10, time.Hour, clk)
	entries := []struct {
		id  string
		vec []float32
	}{
		{"url:https://exact.test/", []float32{1, 0, 0}},
		{"url:https://close.test/", []float32{0.9, 0.1, 0}},
		{"url:https://far.test/", []float32{0, 1, 0}},
		{"url:https://b-tie.test/", []float32{0.5, 0.5, 0}},
		{"url:https://a-tie.test/", []float32{0.5, 0.5, 0}},
		{"url:https://opposite.test/", []float32{-1, 0, 0}},
	}
	for _, e := range entries {
		if err := s.Put(ctx, e.id, e.vec, map[string]string{"url": e.id}); err != nil {
			t.Fatal(err)
		}
	}
	hits, err := s.Search(ctx, []float32{1, 0, 0}, 10)
	if err != nil {
		t.Fatal(err)
	}
	// The opposite vector is not a neighbour and must not be returned at all.
	for _, h := range hits {
		if h.ID == "url:https://opposite.test/" {
			t.Fatal("anti-parallel vector returned as a neighbour")
		}
	}
	if len(hits) < 4 {
		t.Fatalf("hits = %v", hits)
	}
	if hits[0].ID != "url:https://exact.test/" {
		t.Fatalf("first hit = %s, want the exact match", hits[0].ID)
	}
	for i := 1; i < len(hits); i++ {
		if hits[i-1].Score < hits[i].Score {
			t.Fatalf("hits not sorted by score: %v", hits)
		}
	}
	// Equal scores fall back to id order, which keeps pagination stable.
	var tieOrder []string
	for _, h := range hits {
		if h.ID == "url:https://a-tie.test/" || h.ID == "url:https://b-tie.test/" {
			tieOrder = append(tieOrder, h.ID)
		}
	}
	if len(tieOrder) != 2 || tieOrder[0] != "url:https://a-tie.test/" {
		t.Fatalf("tie order = %v, want a-tie before b-tie", tieOrder)
	}
	// k is honoured.
	limited, err := s.Search(ctx, []float32{1, 0, 0}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 {
		t.Fatalf("k=2 returned %d hits", len(limited))
	}
}

func TestMemoryStoreTTLEviction(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestStore(10, 50*time.Millisecond, clk)
	if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	clk.advance(49 * time.Millisecond)
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); !ok {
		t.Fatal("entry expired before its TTL")
	}
	clk.advance(2 * time.Millisecond)
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); ok {
		t.Fatal("entry outlived its TTL")
	}
	if s.Len() != 0 {
		t.Fatalf("Len() = %d after expiry", s.Len())
	}
	hits, err := s.Search(ctx, []float32{1, 0}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("expired entry still searchable: %v", hits)
	}

	// A fresh Put after expiry starts a new TTL window.
	if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.Get(ctx, "url:https://a.test/"); !ok {
		t.Fatal("re-put entry not found")
	}
}

func TestMemoryStoreBound(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{t: time.Unix(1700000000, 0)}
	s := newTestStore(2, time.Hour, clk)
	ids := []string{"url:https://1.test/", "url:https://2.test/", "url:https://3.test/"}
	for _, id := range ids {
		if err := s.Put(ctx, id, []float32{1, 0}, nil); err != nil {
			t.Fatal(err)
		}
		clk.advance(time.Second)
	}
	if s.Len() != 2 {
		t.Fatalf("Len() = %d, want the bound 2", s.Len())
	}
	// The oldest write is the one that goes.
	if _, _, ok := s.Get(ctx, ids[0]); ok {
		t.Fatal("oldest entry survived eviction")
	}
	for _, id := range ids[1:] {
		if _, _, ok := s.Get(ctx, id); !ok {
			t.Fatalf("%s was evicted instead of the oldest entry", id)
		}
	}
}

func TestMemoryStoreDefaultsAndInvalidInput(t *testing.T) {
	ctx := context.Background()
	// Zero everything: the store still works instead of storing nothing.
	s := NewMemoryStore(Config{})
	if err := s.Put(ctx, "url:https://a.test/", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if s.Len() != 1 {
		t.Fatalf("default store Len() = %d", s.Len())
	}
	if err := s.Put(ctx, "url:https://b.test/", nil, nil); !errors.Is(err, ErrEmptyVector) {
		t.Fatalf("empty vector error = %v, want ErrEmptyVector", err)
	}
	if err := s.Put(ctx, "", []float32{1}, nil); err == nil {
		t.Fatal("empty id accepted")
	}
	hits, err := s.Search(ctx, nil, 5)
	if err != nil || len(hits) != 0 {
		t.Fatalf("Search(nil) = %v, %v", hits, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Put(cancelled, "url:https://c.test/", []float32{1}, nil); err == nil {
		t.Fatal("cancelled context accepted by Put")
	}
	if _, err := s.Search(cancelled, []float32{1}, 5); err == nil {
		t.Fatal("cancelled context accepted by Search")
	}
}

func TestCosine(t *testing.T) {
	cases := []struct {
		name string
		a, b []float32
		want float64
	}{
		{"identical", []float32{1, 2, 3}, []float32{1, 2, 3}, 1},
		{"orthogonal", []float32{1, 0}, []float32{0, 1}, 0},
		{"opposite", []float32{1, 0}, []float32{-1, 0}, -1},
		{"scaled", []float32{1, 1}, []float32{4, 4}, 1},
		{"zero vector", []float32{0, 0}, []float32{1, 1}, 0},
		{"disjoint width", []float32{1, 0, 0}, []float32{1, 0}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Cosine(tc.a, tc.b); math.Abs(got-tc.want) > 1e-6 {
				t.Fatalf("Cosine = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeKeepsZeroVector(t *testing.T) {
	zero := []float32{0, 0, 0}
	got := Normalize(zero)
	for _, v := range got {
		if v != 0 || math.IsNaN(float64(v)) {
			t.Fatalf("zero vector normalized to %v", got)
		}
	}
}
