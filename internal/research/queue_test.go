package research

// Tests for the shared backlog.
//
// The Redis half is tested against a real server (skipped without
// TAVILYD_TEST_REDIS_URL) because the behaviour that matters is in the commands
// themselves: BLMOVE's atomicity, LMOVE's per-item safety, and key expiry. A fake
// would only test the fake. Everything that can be decided without a server -
// identity sanitising, the in-process fallback, interface conformance - runs always.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestSanitizeReplicaID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"replica-1", "replica-1"},
		{"  spaced  ", "spaced"},
		{"host:8080", "host-8080"},   // a colon would make the key confusing
		{"a/b\\c d", "a-b-c-d"},      // separators collapse to dashes
		{"..hidden..", "..hidden.."}, // dots are legal: hostnames are full of them
		{strings.Repeat("x", 100), strings.Repeat("x", 64)},
	}
	for _, tc := range cases {
		if got := sanitizeReplicaID(tc.in); got != tc.want {
			t.Fatalf("sanitizeReplicaID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// A string with no usable characters must not collapse to the empty id, because
	// every such replica would share one backlog.
	hashA := sanitizeReplicaID("!!!")
	hashB := sanitizeReplicaID("???")
	if hashA == "" || hashA == hashB {
		t.Fatalf("punctuation-only ids collided or vanished: %q vs %q", hashA, hashB)
	}
	if sanitizeReplicaID("") == "" {
		t.Fatal("the empty id was not replaced with the hostname")
	}
}

func TestMemQueue(t *testing.T) {
	ctx := context.Background()
	q := NewMemQueue(2)

	if depth, _ := q.Depth(ctx); depth != 0 {
		t.Fatalf("fresh queue depth = %d", depth)
	}
	if err := q.Push(ctx, "a"); err != nil {
		t.Fatalf("push a: %v", err)
	}
	if err := q.Push(ctx, "b"); err != nil {
		t.Fatalf("push b: %v", err)
	}
	if err := q.Push(ctx, "c"); !errors.Is(err, ErrBusy) {
		t.Fatalf("push past the cap = %v, want ErrBusy", err)
	}

	id, err := q.Pop(ctx, time.Millisecond)
	if err != nil || id != "a" {
		t.Fatalf("pop = %q, %v; want a (FIFO)", id, err)
	}
	if err := q.Ack(ctx, id); err != nil { // no-op, must not fail
		t.Fatalf("ack: %v", err)
	}

	// Cancel removes one specific id and leaves the rest in order.
	if err := q.Remove(ctx, "c"); err != nil {
		t.Fatalf("remove missing id: %v", err)
	}
	if err := q.Push(ctx, "c"); err != nil {
		t.Fatalf("push c: %v", err)
	}
	if err := q.Remove(ctx, "c"); err != nil {
		t.Fatalf("remove c: %v", err)
	}
	if id, _ := q.Pop(ctx, time.Millisecond); id != "b" {
		t.Fatalf("after remove, pop = %q, want b", id)
	}
	if id, _ := q.Pop(ctx, 20*time.Millisecond); id != "" {
		t.Fatalf("pop from empty queue = %q, want empty", id)
	}

	// A cancelled context must return promptly rather than block for the timeout.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if id, _ := q.Pop(cctx, time.Second); id != "" {
		t.Fatalf("pop on a cancelled context returned %q", id)
	}
}

// Both implementations have to satisfy the interface the manager uses.
func TestQueueImplementations(t *testing.T) {
	var _ Queue = NewMemQueue(1)
	var _ Queue = (*ReplicaQueue)(nil)
}

// ---------------------------------------------------------------- Redis tests

// resetResearchNamespace clears the research keys in the test database.
//
// Reclaim scans every `research:q:v1:*` key by design, so a queue left behind by an
// interrupted run would be adopted by the next test and inflate its "moved" count.
// The C1 test database is scratch by contract; the prefix keeps this from touching
// anything else that happens to live in it.
func resetResearchNamespace(t *testing.T, rdb *redis.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, "research:*", 100).Result()
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		if len(keys) > 0 {
			if err := rdb.Del(ctx, keys...).Err(); err != nil {
				t.Fatalf("del: %v", err)
			}
		}
		cursor = next
		if cursor == 0 {
			return
		}
	}
}

// newQueue builds a queue with a unique id per test so runs cannot see each other.
func newQueue(t *testing.T, id string, limit int) *ReplicaQueue {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("TAVILYD_TEST_REDIS_URL"))
	if url == "" {
		t.Skip("TAVILYD_TEST_REDIS_URL is not set")
	}
	q, err := NewReplicaQueue(url, id, limit, nil)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	resetResearchNamespace(t, q.rdb)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = q.rdb.Del(ctx, q.listKey, q.procKey, q.alive).Err()
		_ = q.Close()
	})
	return q
}

func uniqueID(prefix string) string {
	return prefix + "-" + time.Now().Format("150405.000000000")
}

// Pop must move the id into the processing list in one step: that is what makes a
// crash mid-run recoverable.
func TestReplicaQueuePopMovesToProcessing(t *testing.T) {
	q := newQueue(t, uniqueID("pop"), 8)
	ctx := context.Background()

	if err := q.Push(ctx, "job-1"); err != nil {
		t.Fatalf("push: %v", err)
	}
	id, err := q.Pop(ctx, time.Second)
	if err != nil || id != "job-1" {
		t.Fatalf("pop = %q, %v", id, err)
	}
	if n, _ := q.rdb.LLen(ctx, q.listKey).Result(); n != 0 {
		t.Fatalf("backlog still holds %d ids", n)
	}
	if n, _ := q.rdb.LLen(ctx, q.procKey).Result(); n != 1 {
		t.Fatalf("processing list holds %d ids, want 1", n)
	}

	// Ack retires it; a second ack is harmless.
	if err := q.Ack(ctx, id); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if err := q.Ack(ctx, id); err != nil {
		t.Fatalf("second ack: %v", err)
	}
	if n, _ := q.rdb.LLen(ctx, q.procKey).Result(); n != 0 {
		t.Fatalf("processing list holds %d ids after ack", n)
	}
}

func TestReplicaQueueAdmissionCap(t *testing.T) {
	q := newQueue(t, uniqueID("cap"), 2)
	ctx := context.Background()

	for _, id := range []string{"a", "b"} {
		if err := q.Push(ctx, id); err != nil {
			t.Fatalf("push %s: %v", id, err)
		}
	}
	if err := q.Push(ctx, "c"); !errors.Is(err, ErrBusy) {
		t.Fatalf("push past the cap = %v, want ErrBusy", err)
	}
	if depth, err := q.Depth(ctx); err != nil || depth != 2 {
		t.Fatalf("depth = %d, %v", depth, err)
	}
}

// Reclaim must adopt both the backlog and the in-flight list of a replica whose
// liveness key is gone, and must leave a live sibling alone.
func TestReplicaQueueReclaim(t *testing.T) {
	ctx := context.Background()
	mine := newQueue(t, uniqueID("mine"), 64)
	dead := newQueue(t, uniqueID("dead"), 64)
	aliveSibling := newQueue(t, uniqueID("alive"), 64)

	// The dead replica has one queued id and one in flight, and no liveness key.
	if err := dead.rdb.RPush(ctx, dead.listKey, "queued-job").Err(); err != nil {
		t.Fatalf("seed backlog: %v", err)
	}
	if err := dead.rdb.RPush(ctx, dead.procKey, "in-flight-job").Err(); err != nil {
		t.Fatalf("seed processing: %v", err)
	}
	// The live sibling has a backlog and a fresh heartbeat.
	if err := aliveSibling.rdb.RPush(ctx, aliveSibling.listKey, "sibling-job").Err(); err != nil {
		t.Fatalf("seed sibling: %v", err)
	}
	if err := aliveSibling.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	moved, err := mine.Reclaim(ctx)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if moved != 2 {
		t.Fatalf("reclaimed %d ids, want 2", moved)
	}
	got, _ := mine.rdb.LRange(ctx, mine.listKey, 0, -1).Result()
	if len(got) != 2 {
		t.Fatalf("my backlog = %v, want the two ids", got)
	}
	// The sibling's id must still be on the sibling.
	if n, _ := aliveSibling.rdb.LLen(ctx, aliveSibling.listKey).Result(); n != 1 {
		t.Fatalf("live sibling's backlog = %d ids, want 1: reclaim stole work from a running replica", n)
	}
	if n, _ := dead.rdb.LLen(ctx, dead.listKey).Result(); n != 0 {
		t.Fatalf("dead backlog still holds %d ids", n)
	}
	if n, _ := dead.rdb.LLen(ctx, dead.procKey).Result(); n != 0 {
		t.Fatalf("dead processing list still holds %d ids", n)
	}
}

// Shutdown deletes the liveness key so the adopt happens immediately, not after the
// TTL. Heartbeat then makes the replica unreclaimable again.
func TestReplicaQueueHeartbeatAndDead(t *testing.T) {
	ctx := context.Background()
	q := newQueue(t, uniqueID("heart"), 8)

	if err := q.Heartbeat(ctx); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	ttl, err := q.rdb.TTL(ctx, q.alive).Result()
	if err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("liveness key has no TTL (%s): a crashed replica would never be reclaimed", ttl)
	}
	if err := q.Dead(ctx); err != nil {
		t.Fatalf("dead: %v", err)
	}
	if n, _ := q.rdb.Exists(ctx, q.alive).Result(); n != 0 {
		t.Fatal("Dead left the liveness key behind")
	}
}

// Two reclaimers racing over one dead sibling must split the work, never duplicate it:
// LMOVE is atomic per item, and this is the test that fails if that is ever replaced
// with a read-then-write.
func TestReplicaQueueReclaimIsAtomic(t *testing.T) {
	ctx := context.Background()
	dead := newQueue(t, uniqueID("dead2"), 64)
	first := newQueue(t, uniqueID("first"), 64)
	second := newQueue(t, uniqueID("second"), 64)

	const n = 40
	for i := 0; i < n; i++ {
		if err := dead.rdb.RPush(ctx, dead.listKey, "job-"+string(rune('a'+i%26))+string(rune('0'+i/26))).Err(); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	type result struct{ moved int }
	results := make(chan result, 2)
	for _, q := range []*ReplicaQueue{first, second} {
		go func(q *ReplicaQueue) {
			moved, _ := q.Reclaim(ctx)
			results <- result{moved: moved}
		}(q)
	}
	total := 0
	for i := 0; i < 2; i++ {
		total += (<-results).moved
	}
	if total != n {
		t.Fatalf("two reclaimers moved %d ids in total, want %d", total, n)
	}
	a, _ := first.rdb.LLen(ctx, first.listKey).Result()
	b, _ := second.rdb.LLen(ctx, second.listKey).Result()
	if a+b != n {
		t.Fatalf("destinations hold %d + %d ids, want %d", a, b, n)
	}
}
