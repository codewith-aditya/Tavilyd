package usage

import (
	"context"
	"testing"
	"time"
)

// TestRecordCoolsDownAfterAFailure pins the behaviour the two-container profile
// depends on: with no Redis to talk to, one request pays for a failed dial and
// the following ones skip the write instead of repeating it on the hot path.
func TestRecordCoolsDownAfterAFailure(t *testing.T) {
	s, err := New("redis://127.0.0.1:1/0")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Record(ctx, "tvly-cold", Delta{Requests: 1}); err == nil {
		t.Fatal("the unreachable Redis did not fail the first write")
	}
	if s.writable() {
		t.Fatal("a failed write did not start the cooldown")
	}

	start := time.Now()
	if err := s.Record(context.Background(), "tvly-cold", Delta{Requests: 1}); err != nil {
		t.Fatalf("a write during the cooldown returned %v, want a silent skip", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("a skipped write took %s; it must not touch the network", elapsed)
	}
}

// TestRecordRetriesAfterCooldown keeps the cooldown from becoming a permanent
// disable: once it expires the store tries Redis again.
func TestRecordRetriesAfterCooldown(t *testing.T) {
	s, err := New("redis://127.0.0.1:1/0")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	s.mu.Lock()
	s.downUntil = time.Now().Add(-time.Millisecond)
	s.mu.Unlock()
	if !s.writable() {
		t.Fatal("an expired cooldown still suppresses writes")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Record(ctx, "tvly-cold", Delta{Requests: 1}); err == nil {
		t.Fatal("the write after the cooldown did not reach Redis")
	}
	if s.writable() {
		t.Fatal("the retried failure did not restart the cooldown")
	}
}
