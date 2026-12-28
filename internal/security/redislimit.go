package security

// A distributed token bucket, so a rate limit means one limit for the whole
// deployment instead of one per process.
//
// The in-process limiter is exact and costs nothing, which is why it is still the
// default. Its flaw appears the moment there are two replicas: each one keeps its
// own bucket, so a caller with a 10 rps limit gets 20 rps by landing on both, and
// gets them unevenly depending on the load balancer. Nobody notices until traffic
// is high enough that the doubled limit stops being harmless.
//
// Redis gives the shared counter. The algorithm is the same token bucket the local
// limiter implements - `x/time/rate` semantics, refilling continuously, refusing
// when a full request does not fit - so switching backends does not change what a
// customer experiences except that it is now correct.
//
// Three decisions worth stating:
//
//   - The bucket state is one hash per caller, expiring when it would be full
//     again. Without an expiry, Redis accumulates a key for every credential and
//     peer address that ever made a request.
//   - The script returns the retry hint in milliseconds, computed from the tokens
//     actually left, so `Retry-After` is real rather than a guess.
//   - Redis being down **allows** the request. A rate limiter is a fairness
//     mechanism, and turning a cache outage into a total outage is the wrong
//     trade: the fallback is counted and logged instead. That is the same posture
//     the credit quota takes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Limiter is the middleware's view of a rate limiter, local or shared.
type Limiter interface {
	// Enabled reports whether limiting is active at all.
	Enabled() bool
	// Allow consumes one token for key and returns a Retry-After hint when refused.
	Allow(ctx context.Context, key string) (bool, time.Duration)
}

// BudgetedLimiter is a Limiter that can also enforce a rate limit the key carries
// itself, chosen at key creation and stored on the key record.
//
// The override is passed per call rather than configured on the limiter because it
// belongs to the credential, not the process: the middleware reads it from the key
// record it has already authenticated. It is a separate interface so a Limiter that
// does not implement it keeps working unchanged - such a deployment simply enforces
// the service-wide budget for every key.
type BudgetedLimiter interface {
	Limiter
	// AllowWith consumes one token for key from a bucket shaped by rps/burst. A zero
	// rps or burst means "use the limiter's service-wide value".
	AllowWith(ctx context.Context, key string, rps float64, burst int) (bool, time.Duration)
}

// Compile-time proof that both backends can enforce a per-key budget.
var (
	_ Limiter         = (*RateLimiter)(nil)
	_ BudgetedLimiter = (*RateLimiter)(nil)
	_ BudgetedLimiter = (*RedisLimiter)(nil)
)

// rateLimitScript is the whole algorithm, executed atomically inside Redis.
//
// KEYS[1] bucket hash
// ARGV[1] capacity (burst)
// ARGV[2] refill rate, tokens per second
// ARGV[3] now, unix milliseconds
// ARGV[4] key TTL in milliseconds
//
// Returns {allowed, retry_ms, tokens_left_floor}.
const rateLimitScript = `
local key      = KEYS[1]
local capacity = tonumber(ARGV[1])
local rate     = tonumber(ARGV[2])
local now      = tonumber(ARGV[3])
local ttl      = tonumber(ARGV[4])

local data   = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(data[1])
local ts     = tonumber(data[2])
if tokens == nil then
  tokens = capacity
  ts     = now
end

-- Continuous refill: the elapsed time since the last write is worth
-- elapsed * rate tokens, capped at the burst size.
local elapsed = (now - ts) / 1000
if elapsed < 0 then elapsed = 0 end
tokens = tokens + elapsed * rate
if tokens > capacity then tokens = capacity end

local allowed = 0
local retry   = 0
if tokens >= 1 then
  tokens  = tokens - 1
  allowed = 1
else
  -- How long until one full token exists. ceil() keeps a caller from retrying a
  -- millisecond early and getting another 429 for its trouble.
  retry = math.ceil((1 - tokens) / rate * 1000)
  if retry < 1 then retry = 1 end
end

redis.call('HSET', key, 'tokens', tokens, 'ts', now)
redis.call('PEXPIRE', key, ttl)
return {allowed, retry, math.floor(tokens)}
`

// RedisLimiter is a token bucket shared by every replica.
//
// There is no bucket TTL field: a bucket's lifetime follows the rate it was created
// with, and a per-key override can differ from the service-wide rate, so the expiry
// is derived per call from the rps/burst actually used.
type RedisLimiter struct {
	rdb   *redis.Client
	rps   float64
	burst int
	log   *slog.Logger
	now   func() time.Time

	// fallbacks counts requests allowed because Redis could not answer. It is a
	// gauge of how much correctness was lost, not of how much traffic there was.
	fallbacks atomic.Int64
	// downUntil is the end of a cooldown, in unix nanoseconds. While it is in the
	// future the limiter does not touch the network at all.
	downUntil atomic.Int64
	// lastWarnUnixNano keeps the fail-open log to one line per warningInterval: the
	// whole point is that Redis is down, and a log line per request would be the
	// second outage.
	lastWarnUnixNano atomic.Int64
}

const (
	redisLimiterWarnInterval = 30 * time.Second
	// redisLimiterCooldown is how long a Redis failure is remembered. Without it,
	// every request pays the dial timeout again while Redis is down, which turns a
	// cache outage into a latency regression on the whole API. Five seconds is long
	// enough to skip the storm and short enough to recover on its own.
	redisLimiterCooldown = 5 * time.Second
	// redisLimiterCallTimeout bounds one script evaluation, including the client's
	// own retries. 120ms is invisible next to a search and still generous for a
	// single Redis round trip.
	redisLimiterCallTimeout = 120 * time.Millisecond
)

// NewRedisLimiter builds the shared limiter. An unreachable Redis is not an error
// at construction time: the first request discovers it and falls back.
func NewRedisLimiter(redisURL string, rps float64, burst int, log *slog.Logger) (*RedisLimiter, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	// Short timeouts and **no retries**. A rate limiter sits in front of every
	// request, so a slow Redis must degrade to "allow" immediately rather than add
	// latency to the API. With the client's default three retries and backoff, one
	// call against a dead port cost 1.7s in a test; that is a latency bug, not a
	// resilience feature, because the next request will discover the same outage.
	opts.DialTimeout = 50 * time.Millisecond
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	opts.MaxRetries = 0
	if burst < 1 {
		burst = 1
	}
	return &RedisLimiter{
		rdb:   redis.NewClient(opts),
		rps:   rps,
		burst: burst,
		log:   log,
		now:   time.Now,
	}, nil
}

// bucketTTL is how long a bucket lives once nobody touches it: long enough to be
// full again (capacity/rate seconds), plus a minute of slack for clock skew.
func bucketTTL(rps float64, burst int) time.Duration {
	if rps <= 0 {
		return time.Minute
	}
	full := time.Duration(float64(burst)/rps*float64(time.Second)) + time.Minute
	if full < time.Minute {
		// A floor of one minute keeps short-lived buckets from thrashing (write,
		// expire, rewrite) without holding state for a caller that left long ago.
		full = time.Minute
	}
	return full
}

// Enabled reports whether limiting is active. rps <= 0 disables it, exactly like
// the local limiter.
func (l *RedisLimiter) Enabled() bool { return l != nil && l.rps > 0 }

// Allow consumes one token for key from the shared bucket.
func (l *RedisLimiter) Allow(ctx context.Context, key string) (bool, time.Duration) {
	// A nil limiter is the "no bucket" configuration: reading its fields would panic
	// on a typed-nil interface, which tests and shutdown paths both produce.
	if l == nil {
		return true, 0
	}
	return l.allow(ctx, key, l.rps, l.burst)
}

// AllowWith consumes one token for key from a shared bucket shaped by the key's own
// rate limit.
//
// The bucket key is still the caller identity, so the override changes the shape of
// that caller's bucket and nothing else: two keys with different limits are two
// hashes in Redis and cannot spend each other's tokens.
func (l *RedisLimiter) AllowWith(ctx context.Context, key string, rps float64, burst int) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	if rps <= 0 {
		rps = l.rps
	}
	if burst < 1 {
		burst = l.burst
	}
	return l.allow(ctx, key, rps, burst)
}

// allow is one script evaluation against the bucket named by key.
func (l *RedisLimiter) allow(ctx context.Context, key string, rps float64, burst int) (bool, time.Duration) {
	if l == nil || rps <= 0 {
		return true, 0
	}
	now := l.now()
	// While a failure is being remembered, answer without touching Redis: the limit
	// is already not being enforced, and paying the timeout again per request only
	// makes the outage worse.
	if until := l.downUntil.Load(); until != 0 && now.UnixNano() < until {
		l.fallbacks.Add(1)
		return true, 0
	}
	// A hard deadline around the call, not just a client timeout. The client has its
	// own pool-level dial retry loop, which measured 1.7s against a dead port no
	// matter how short DialTimeout was; cancelling the context ends that loop
	// immediately, so the worst case a request can pay here is bounded and known.
	evalCtx, cancel := context.WithTimeout(ctx, redisLimiterCallTimeout)
	defer cancel()
	res, err := l.rdb.Eval(evalCtx, rateLimitScript,
		[]string{redisLimitKey(key)},
		burst, rps, now.UnixMilli(), bucketTTL(rps, burst).Milliseconds(),
	).Slice()
	if err != nil {
		l.markDown(err)
		return true, 0
	}
	// A script that answers with the wrong shape is a bug, not a Redis outage, but
	// the request path still cannot fail because of it.
	if len(res) != 3 {
		l.failOpen(fmt.Errorf("unexpected script reply: %v", res))
		return true, 0
	}
	allowed, _ := res[0].(int64)
	retryMS, _ := res[1].(int64)
	if allowed == 1 {
		return true, 0
	}
	retry := time.Duration(retryMS) * time.Millisecond
	if retry <= 0 {
		retry = time.Second
	}
	return false, retry
}

// markDown starts a cooldown and records the failure.
func (l *RedisLimiter) markDown(err error) {
	l.downUntil.Store(l.now().Add(redisLimiterCooldown).UnixNano())
	l.failOpen(err)
}

// failOpen records and logs a Redis failure, then lets the request through.
func (l *RedisLimiter) failOpen(err error) {
	l.fallbacks.Add(1)
	now := l.now().UnixNano()
	last := l.lastWarnUnixNano.Load()
	if now-last < int64(redisLimiterWarnInterval) || !l.lastWarnUnixNano.CompareAndSwap(last, now) {
		return
	}
	if l.log != nil {
		l.log.Warn("shared rate limiter unavailable, allowing requests",
			"error", err, "fallbacks", l.fallbacks.Load(),
			"consequence", "limits are not enforced while Redis is down")
	}
}

// Cooling reports whether the limiter is currently skipping Redis after a failure.
func (l *RedisLimiter) Cooling() bool {
	if l == nil {
		return false
	}
	until := l.downUntil.Load()
	return until != 0 && l.now().UnixNano() < until
}

// Fallbacks reports how many requests were allowed without a decision from Redis.
func (l *RedisLimiter) Fallbacks() int64 {
	if l == nil {
		return 0
	}
	return l.fallbacks.Load()
}

// Close releases the Redis pool. It is idempotent: shutdown paths and tests both
// end up calling it twice, and "client is closed" from the second call is noise.
func (l *RedisLimiter) Close() error {
	if l == nil || l.rdb == nil {
		return nil
	}
	if err := l.rdb.Close(); err != nil && !errors.Is(err, redis.ErrClosed) {
		return err
	}
	return nil
}

// redisLimitKey names the bucket. The identity arriving here is already either
// "key:<hash>" or "ip:<host>"; hashing it again keeps peer addresses out of the
// Redis keyspace, where operators and backups can see them.
func redisLimitKey(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return "rl:v1:" + hex.EncodeToString(sum[:8])
}
