package usage

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

var periodNow = time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)

func TestPeriodLabel(t *testing.T) {
	cases := []struct {
		selector string
		want     string
		wantErr  bool
	}{
		{"", PeriodAll, false},
		{"all", PeriodAll, false},
		{"ALL", PeriodAll, false},
		{"all-time", PeriodAll, false},
		{"lifetime", PeriodAll, false},
		{"month", "2026-12", false},
		{"Month", "2026-12", false},
		{"current", "2026-12", false},
		{"this-month", "2026-12", false},
		{"2026-01", "2026-01", false},
		{"2025-07", "2025-07", false},
		{"2026-13", "", true},
		{"2026-1", "", true},
		{"december", "", true},
		{"last month", "", true},
	}
	for _, tc := range cases {
		got, err := PeriodLabel(tc.selector, periodNow)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("selector %q: want error, got %q", tc.selector, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("selector %q: unexpected error %v", tc.selector, err)
		}
		if got != tc.want {
			t.Fatalf("selector %q: got %q, want %q", tc.selector, got, tc.want)
		}
	}
}

func TestPeriodBounds(t *testing.T) {
	if _, _, ok := PeriodBounds(PeriodAll, periodNow); ok {
		t.Fatal("the lifetime bucket must not advertise bounds")
	}
	start, end, ok := PeriodBounds("2026-12", periodNow)
	if !ok {
		t.Fatal("a month label must have bounds")
	}
	if want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); !start.Equal(want) {
		t.Fatalf("start = %v, want %v", start, want)
	}
	if want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC); !end.Equal(want) {
		t.Fatalf("end = %v, want %v (year rollover)", end, want)
	}
	// A leap January and a short February must still line up.
	feb := time.Date(2028, 2, 15, 0, 0, 0, 0, time.UTC)
	start, end, ok = PeriodBounds("2028-02", feb)
	if !ok || !start.Equal(time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC)) ||
		!end.Equal(time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("february bounds wrong: %v .. %v", start, end)
	}
	if _, _, ok := PeriodBounds("nonsense", periodNow); ok {
		t.Fatal("an invalid label must not produce bounds")
	}
}

func TestUsagePeriodKeyIsolation(t *testing.T) {
	lifetime := usagePeriodKey("key-a", PeriodAll)
	month := usagePeriodKey("key-a", "2026-12")
	otherMonth := usagePeriodKey("key-a", "2026-11")
	otherKey := usagePeriodKey("key-b", "2026-12")

	if lifetime != usageKey("key-a") {
		t.Fatal("the lifetime bucket must keep its original key")
	}
	if month == lifetime || month == otherMonth || month == otherKey {
		t.Fatalf("period keys collide: %q %q %q %q", lifetime, month, otherMonth, otherKey)
	}
	if !strings.HasPrefix(month, "usage:v2p:") || !strings.HasSuffix(month, ":2026-12") {
		t.Fatalf("unexpected month key shape: %q", month)
	}
	// The API key must never be readable in Redis.
	for _, key := range []string{month, lifetime} {
		if strings.Contains(key, "key-a") {
			t.Fatalf("key %q leaks the credential", key)
		}
	}
}

// TestStoreRecordsBothPeriods needs a real Redis: set REDIS_TEST_URL to run it.
//
//	REDIS_TEST_URL=redis://127.0.0.1:6379/9 go test ./internal/usage -run TestStoreRecordsBothPeriods -v
func TestStoreRecordsBothPeriods(t *testing.T) {
	url := os.Getenv("REDIS_TEST_URL")
	if url == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	store, err := New(url)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	key := "period-test-" + time.Now().Format(time.RFC3339Nano)

	delta := Delta{Requests: 3, Searches: 2, Credits: 5, TokensIn: 100, TokensOut: 250}
	if err := store.Record(ctx, key, delta); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := store.Record(ctx, key, Delta{Credits: 1}); err != nil {
		t.Fatalf("record second batch: %v", err)
	}

	all, err := store.SnapshotPeriod(ctx, key, PeriodAll)
	if err != nil {
		t.Fatalf("snapshot all: %v", err)
	}
	if all.Requests != 3 || all.Searches != 2 || all.Credits != 6 || all.TokensOut != 250 {
		t.Fatalf("lifetime counters wrong: %+v", all)
	}

	month, err := store.SnapshotPeriod(ctx, key, time.Now().UTC().Format("2006-01"))
	if err != nil {
		t.Fatalf("snapshot month: %v", err)
	}
	if month.Credits != 6 {
		t.Fatalf("monthly credits = %d, want 6 (both batches)", month.Credits)
	}

	// A month with no traffic must read as zero, not as the lifetime total.
	empty, err := store.SnapshotPeriod(ctx, key, "1999-01")
	if err != nil {
		t.Fatalf("snapshot empty month: %v", err)
	}
	if empty.Credits != 0 || empty.Requests != 0 {
		t.Fatalf("a quiet month returned data: %+v", empty)
	}
}
