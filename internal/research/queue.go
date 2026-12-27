package research

// The job queue, moved out of the process.
//
// It used to be a buffered channel. A channel is the right shape for a single process
// and the wrong one for a deployment: a job accepted by replica A was invisible to
// replica B, and a restart silently dropped everything that had not started yet - the
// job stayed "pending" in Redis until RESEARCH_RESULT_TTL expired, which a polling
// client sees as a job that never finishes.
//
// The replacement keeps the same shape (push an id, pop an id) and adds three
// properties:
//
//   - Durability. The id sits in a Redis list, so a restart re-reads it.
//   - Ownership. Each replica drains its *own* list. That is deliberate: the SSE
//     subscriber for a job lives in the process that accepted the request, so the
//     replica that accepted it must be the one that runs it. A shared stream would
//     start jobs sooner and break every streaming client.
//   - Crash safety. Popping moves the id into a processing list in the same atomic
//     command (BLMOVE), so a worker that dies mid-run leaves the job recoverable
//     rather than stranded in "in_progress" until the result TTL expires.
//
// Ownership needs a way to notice that an owner is gone, otherwise a crashed replica's
// lists are never drained. Each replica refreshes a key with a short TTL
// (`research:alive:v1:<id>`); a supervisor on every replica looks for lists whose
// owner key has expired and moves those ids into its own list with LMOVE, which is
// atomic per item, so two reclaimers cannot both take the same job.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	queueKeyPrefix   = "research:q:v1:"
	processingPrefix = "research:proc:v1:"
	aliveKeyPrefix   = "research:alive:v1:"
	heartbeatEvery   = 5 * time.Second
	heartbeatTTL     = 15 * time.Second
	reclaimEvery     = 10 * time.Second
	reclaimBatch     = 64
	popBlockDuration = 2 * time.Second
)

// Queue is the worker pool's view of the backlog.
//
// Pop returns ("", nil) when the wait elapsed with nothing to do: a worker loop must
// not treat that as an error or it will spin. It is an interface so tests (and a
// manager built without Redis) can substitute an in-process implementation without
// the manager knowing.
type Queue interface {
	// Push adds a job id, or reports ErrBusy when the backlog is at its cap.
	Push(ctx context.Context, id string) error
	// Pop waits up to wait for the next id and takes ownership of it. "" means
	// "nothing arrived".
	Pop(ctx context.Context, wait time.Duration) (string, error)
	// Ack retires an id after its job reached a terminal state.
	Ack(ctx context.Context, id string) error
	// Remove drops a specific id that has not started (cancel).
	Remove(ctx context.Context, id string) error
	// Depth reports how many ids are waiting, for admission control.
	Depth(ctx context.Context) (int64, error)
}

// ReplicaQueue is the Redis implementation: one backlog per replica, one processing
// list per replica, and a liveness key.
type ReplicaQueue struct {
	rdb     *redis.Client
	id      string
	limit   int
	log     *slog.Logger
	now     func() time.Time
	listKey string
	procKey string
	alive   string
}

// NewReplicaQueue builds the queue for this process.
//
// The replica id must be stable across restarts, otherwise a replica that comes back
// up finds its own backlog orphaned and has to wait for a sibling to adopt it.
// REPLICA_ID wins; otherwise hostname and address are enough to be unique per
// container and stable per restart.
func NewReplicaQueue(redisURL, replicaID string, limit int, log *slog.Logger) (*ReplicaQueue, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.MaxRetries = 1
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = popBlockDuration + time.Second
	opts.WriteTimeout = 500 * time.Millisecond
	if limit < 1 {
		limit = 1
	}
	id := sanitizeReplicaID(replicaID)
	return &ReplicaQueue{
		rdb:     redis.NewClient(opts),
		id:      id,
		limit:   limit,
		log:     log,
		now:     time.Now,
		listKey: queueKeyPrefix + id,
		procKey: processingPrefix + id,
		alive:   aliveKeyPrefix + id,
	}, nil
}

// sanitizeReplicaID keeps the id to characters that are safe in a Redis key and
// readable in a log line. A hostname with a colon (host:port) is normal input here.
func sanitizeReplicaID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown"
		}
		raw = host
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		// A pure-punctuation id would collide with every other such id.
		sum := sha256.Sum256([]byte(raw))
		out = hex.EncodeToString(sum[:4])
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// ID reports this replica's queue identity.
func (q *ReplicaQueue) ID() string {
	if q == nil {
		return ""
	}
	return q.id
}

// Push appends a job id, refusing when the backlog is already at the cap.
func (q *ReplicaQueue) Push(ctx context.Context, id string) error {
	if q == nil || id == "" {
		return ErrUnavailable
	}
	depth, err := q.Depth(ctx)
	if err != nil {
		return ErrUnavailable
	}
	if depth >= int64(q.limit) {
		return &BusyError{Kind: BusyQueue, Depth: int(depth), QueueLimit: q.limit}
	}
	if err := q.rdb.RPush(ctx, q.listKey, id).Err(); err != nil {
		return ErrUnavailable
	}
	return nil
}

// Pop blocks for up to wait and moves the next id from the backlog into this replica's
// processing list, or returns "" when nothing arrives.
//
// BLMOVE does the blocking and the move in one atomic command, which is what makes a
// crash safe: an id is either still queued or visibly in flight, never in neither
// place. A plain BLPOP would drop the id the moment the worker took it.
func (q *ReplicaQueue) Pop(ctx context.Context, wait time.Duration) (string, error) {
	if q == nil {
		return "", ErrUnavailable
	}
	if wait <= 0 {
		wait = popBlockDuration
	}
	id, err := q.rdb.BLMove(ctx, q.listKey, q.procKey, "LEFT", "RIGHT", wait).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return "", nil
		}
		// A cancelled context is the normal shutdown path, not a failure.
		if ctx.Err() != nil {
			return "", nil
		}
		return "", ErrUnavailable
	}
	return id, nil
}

// Ack retires an id once its job is finished. Leaving it in the processing list would
// make it look like work in flight to every future reclaim.
func (q *ReplicaQueue) Ack(ctx context.Context, id string) error {
	if q == nil || id == "" {
		return nil
	}
	return q.rdb.LRem(ctx, q.procKey, 0, id).Err()
}

// Remove drops one id from this replica's backlog (cancel before the job started).
func (q *ReplicaQueue) Remove(ctx context.Context, id string) error {
	if q == nil || id == "" {
		return nil
	}
	return q.rdb.LRem(ctx, q.listKey, 0, id).Err()
}

// Depth reports the backlog length.
func (q *ReplicaQueue) Depth(ctx context.Context) (int64, error) {
	if q == nil {
		return 0, ErrUnavailable
	}
	n, err := q.rdb.LLen(ctx, q.listKey).Result()
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Heartbeat refreshes the liveness key. Without it a crashed replica's backlog is
// indistinguishable from a busy one's, and reclaim would steal work that is running.
func (q *ReplicaQueue) Heartbeat(ctx context.Context) error {
	if q == nil {
		return nil
	}
	return q.rdb.Set(ctx, q.alive, "1", heartbeatTTL).Err()
}

// Dead deletes the liveness key on shutdown, so a sibling reclaims this replica's
// backlog immediately instead of waiting out the TTL.
func (q *ReplicaQueue) Dead(ctx context.Context) error {
	if q == nil {
		return nil
	}
	return q.rdb.Del(ctx, q.alive).Err()
}

// Reclaim moves ids from the lists of replicas whose liveness key expired into this
// replica's backlog.
//
// LMOVE is atomic per item, so two replicas reclaiming the same dead sibling split the
// work instead of duplicating it. Completed jobs are retired by the worker after it
// loads them, because the queue only carries ids.
func (q *ReplicaQueue) Reclaim(ctx context.Context) (int, error) {
	if q == nil {
		return 0, nil
	}
	keys, err := q.scanQueues(ctx)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, key := range keys {
		owner := strings.TrimPrefix(key, queueKeyPrefix)
		if owner == q.id {
			continue
		}
		alive, aerr := q.rdb.Exists(ctx, aliveKeyPrefix+owner).Result()
		if aerr != nil {
			return moved, aerr
		}
		if alive > 0 {
			continue
		}
		// Two sources per dead replica: what it had not started, and what it had in
		// flight. The second is why a crash mid-run does not strand a job.
		for _, src := range []string{key, processingPrefix + owner} {
			for i := 0; i < reclaimBatch; i++ {
				id, lerr := q.rdb.LMove(ctx, src, q.listKey, "RIGHT", "LEFT").Result()
				if lerr != nil {
					if errors.Is(lerr, redis.Nil) {
						break // that list is empty now
					}
					return moved, lerr
				}
				if id == "" {
					break
				}
				moved++
			}
		}
		if q.log != nil && moved > 0 {
			q.log.Info("research: reclaimed jobs from a stopped replica",
				"from", owner, "moved", moved)
		}
	}
	return moved, nil
}

// scanQueues lists every replica's backlog without KEYS: SCAN is the only way to do
// that on a database that may hold other tenants' keys. Processing lists are derived
// from the owner id of their queue key, so they need no second scan.
func (q *ReplicaQueue) scanQueues(ctx context.Context) ([]string, error) {
	var (
		cursor uint64
		out    []string
	)
	for {
		keys, next, err := q.rdb.Scan(ctx, cursor, queueKeyPrefix+"*", 100).Result()
		if err != nil {
			return nil, err
		}
		out = append(out, keys...)
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// Close releases the client. The lists are deliberately left in place: a restart with
// the same replica id picks its backlog up, and a sibling reclaims it otherwise.
func (q *ReplicaQueue) Close() error {
	if q == nil || q.rdb == nil {
		return nil
	}
	return q.rdb.Close()
}

// ---------------------------------------------------------------------------
// In-process fallback
// ---------------------------------------------------------------------------

// memQueue is the old channel behaviour, kept for tests and for a manager built
// without Redis. It is not durable and not shared; that is the whole difference.
type memQueue struct {
	ch    chan string
	limit int
}

// NewMemQueue builds the in-process queue.
func NewMemQueue(limit int) *memQueue {
	if limit < 1 {
		limit = 1
	}
	return &memQueue{ch: make(chan string, limit), limit: limit}
}

func (q *memQueue) Push(_ context.Context, id string) error {
	select {
	case q.ch <- id:
		return nil
	default:
		return &BusyError{Kind: BusyQueue, Depth: len(q.ch), QueueLimit: q.limit}
	}
}

func (q *memQueue) Pop(ctx context.Context, wait time.Duration) (string, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case id := <-q.ch:
		return id, nil
	case <-ctx.Done():
		return "", nil
	case <-timer.C:
		return "", nil
	}
}

// Ack is a no-op: the channel entry is the whole record, and Pop already took it.
func (q *memQueue) Ack(context.Context, string) error { return nil }

func (q *memQueue) Remove(_ context.Context, id string) error {
	// Draining and re-pushing preserves order for everything except the cancelled id,
	// which is exactly the contract: "forget this one".
	n := len(q.ch)
	for i := 0; i < n; i++ {
		got := <-q.ch
		if got != id {
			q.ch <- got
		}
	}
	return nil
}

func (q *memQueue) Depth(context.Context) (int64, error) { return int64(len(q.ch)), nil }
