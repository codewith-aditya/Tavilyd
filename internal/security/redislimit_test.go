package security

// Tests for the shared (Redis) token bucket.
//
// The interesting properties split in two. The cheap ones - key naming, disabled
// behaviour, fail-open, cleanup - are unit tests here. The algorithm itself lives in
// a Lua script inside Redis, so it can only be tested against a real server: those
// tests run when TAVILYD_TEST_REDIS_URL is set and skip otherwise, which keeps `go
// test ./...` offline while still letting the deploy pipeline exercise them.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisLimitKeyIsOpaque(t *testing.T) {
	const identity = "ip:203.0.113.9"
	got := redisLimitKey(identity)

	if !strings.HasPrefix(got, "rl:v1:") {
		t.Fatalf("key = %q, want the rl:v1: prefix", got)
	}
	if len(got) != len("rl:v1:")+16 {
		t.Fatalf("key = %q, want 8 bytes of hex after the prefix", got)
	}
	if strings.Contains(got, identity) || strings.Contains(got, "203.0.113.9") {
		t.Fatalf("key %q contains the identity it was derived from", got)
	}
	if again := redisLimitKey(identity); again != got {
		t.Fatalf("key is not stable: %q then %q", got, again)
	}
	if other := redisLimitKey("ip:203.0.113.10"); other == got {
		t.Fatal("two different identities share one bucket")
	}
	// The two kinds of identity must not collide either.
	if redisLimitKey("key:abc") == redisLimitKey("ip:abc") {
		t.Fatal("a key identity and an address identity produced the same bucket")
	}
}

func TestRedisLimiterDisabled(t *testing.T) {
	limiter, err := NewRedisLimiter("redis://127.0.0.1:6399/0", 0, 5, nil)
	if err != nil {
		t.Fatalf("constructing a disabled limiter failed: %v", err)
	}
	defer func() { _ = limiter.Close() }()

	if limiter.Enabled() {
		t.Fatal("rps=0 reported Enabled")
	}
	for i := 0; i < 10; i++ {
		ok, retry := limiter.Allow(context.Background(), "ip:127.0.0.1")
		if !ok || retry != 0 {
			t.Fatalf("disabled limiter refused request %d (retry %s)", i, retry)
		}
	}
	// Nothing was attempted against Redis, so nothing can have fallen back.
	if got := limiter.Fallbacks(); got != 0 {
		t.Fatalf("disabled limiter counted %d fallbacks", got)
	}
}

// An unreachable Redis must not refuse traffic: a fairness mechanism is not worth
// an outage. It must be counted, and it must return quickly.
func TestRedisLimiterFailsOpen(t *testing.T) {
	// Port 1 is closed on every sane host, and the client's timeouts are 200ms.
	limiter, err := NewRedisLimiter("redis://127.0.0.1:1/0", 10, 5, nil)
	if err != nil {
		t.Fatalf("construct failed: %v", err)
	}
	defer func() { _ = limiter.Close() }()

	start := time.Now()
	for i := 0; i < 3; i++ {
		ok, retry := limiter.Allow(context.Background(), "key:abc")
		if !ok {
			t.Fatalf("request %d was refused while Redis was unreachable", i)
		}
		if retry != 0 {
			t.Fatalf("request %d carried a retry hint of %s while failing open", i, retry)
		}
	}
	elapsed := time.Since(start)
	if got := limiter.Fallbacks(); got != 3 {
		t.Fatalf("fallbacks = %d, want 3: a fail-open decision has to be visible", got)
	}
	// Three calls against a dead port with retries disabled: a fraction of a second
	// each. Anything near a second per call is latency added to every request.
	if elapsed > 2*time.Second {
		t.Fatalf("fail-open path took %s, want it bounded by the client timeout", elapsed)
	}
}

func TestRedisLimiterNilAndClose(t *testing.T) {
	var nilLimiter *RedisLimiter
	if nilLimiter.Enabled() || nilLimiter.Fallbacks() != 0 {
		t.Fatal("a nil limiter reported state")
	}
	if ok, _ := nilLimiter.Allow(context.Background(), "x"); !ok {
		t.Fatal("a nil limiter refused a request")
	}
	if err := nilLimiter.Close(); err != nil {
		t.Fatalf("closing a nil limiter returned %v", err)
	}

	limiter, err := NewRedisLimiter("redis://127.0.0.1:6399/0", 10, 5, nil)
	if err != nil {
		t.Fatalf("construct failed: %v", err)
	}
	if err := limiter.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Closing twice must not panic: shutdown paths are not always tidy.
	if err := limiter.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestRedisLimiterBucketTTL(t *testing.T) {
	// Refill time plus a minute of slack, never below two minutes.
	if got, want := bucketTTL(10, 20), 2*time.Second+time.Minute; got != want {
		t.Fatalf("bucketTTL(10,20) = %s, want %s", got, want)
	}
	// A very slow refill dominates the floor: 1000s to refill plus a minute.
	if got, want := bucketTTL(0.001, 1), 1000*time.Second+time.Minute; got != want {
		t.Fatalf("bucketTTL(0.001,1) = %s, want %s", got, want)
	}
	if got := bucketTTL(0, 5); got != time.Minute {
		t.Fatalf("bucketTTL(0,5) = %s, want one minute for a disabled limiter", got)
	}
}

// The interface has two implementations and the middleware must not care which one
// it was handed.
func TestLimiterInterface(t *testing.T) {
	var local Limiter = NewRateLimiter(5, 2, time.Minute)
	if !local.Enabled() {
		t.Fatal("local limiter reported disabled")
	}
	if ok, _ := local.Allow(context.Background(), "key:a"); !ok {
		t.Fatal("local limiter refused the first request")
	}

	shared, err := NewRedisLimiter("redis://127.0.0.1:1/0", 5, 2, nil)
	if err != nil {
		t.Fatalf("construct failed: %v", err)
	}
	defer func() { _ = shared.Close() }()
	var asInterface Limiter = shared
	if !asInterface.Enabled() {
		t.Fatal("shared limiter reported disabled")
	}
	if ok, _ := asInterface.Allow(context.Background(), "key:a"); !ok {
		t.Fatal("shared limiter did not fail open")
	}
}

// ---------------------------------------------------------------------------
// Integration tests: real Redis, skipped when no URL is provided.
// ---------------------------------------------------------------------------

// testRedisURL returns the URL of a Redis to test against, or skips the test. It is
// deliberately not REDIS_URL: a developer with production credentials in their
// environment should not have `go test` write buckets into it.
func testRedisURL(t *testing.T) string {
	t.Helper()
	url := strings.TrimSpace(os.Getenv("TAVILYD_TEST_REDIS_URL"))
	if url == "" {
		t.Skip("TAVILYD_TEST_REDIS_URL is not set")
	}
	return url
}

// TestRedisLimiterBurstAndRefill is the algorithm itself: a burst of N is allowed,
// the next one is refused with a real retry hint, and waiting long enough refills.
func TestRedisLimiterBurstAndRefill(t *testing.T) {
	url := testRedisURL(t)

	// 5 tokens per second, burst 3: refill is fast enough for a short test.
	limiter, err := NewRedisLimiter(url, 5, 3, nil)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	defer func() { _ = limiter.Close() }()

	identity := "test:burst:" + time.Now().Format("150405.000000000")
	ctx := context.Background()

	allowed := 0
	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow(ctx, identity); ok {
			allowed++
		}
	}
	if allowed != 3 {
		t.Fatalf("burst allowed %d tokens, want 3", allowed)
	}
	ok, retry := limiter.Allow(ctx, identity)
	if ok {
		t.Fatal("the fourth request in a burst of 3 was allowed")
	}
	if retry <= 0 || retry > time.Second {
		t.Fatalf("retry hint = %s, want a positive value under a second at 5 rps", retry)
	}
	if got := limiter.Fallbacks(); got != 0 {
		t.Fatalf("fallbacks = %d: a working Redis must not be counted as down", got)
	}

	// 200ms at 5 rps is one token.
	time.Sleep(250 * time.Millisecond)
	if ok, _ := limiter.Allow(ctx, identity); !ok {
		t.Fatal("no token was refilled after 250ms at 5 rps")
	}
}

// TestRedisLimiterIsShared is the reason the backend exists: two limiters, one
// budget - the two replicas must not each allow the burst.
func TestRedisLimiterIsShared(t *testing.T) {
	url := testRedisURL(t)

	replicaA, err := NewRedisLimiter(url, 1, 2, nil)
	if err != nil {
		t.Fatalf("construct A: %v", err)
	}
	defer func() { _ = replicaA.Close() }()
	replicaB, err := NewRedisLimiter(url, 1, 2, nil)
	if err != nil {
		t.Fatalf("construct B: %v", err)
	}
	defer func() { _ = replicaB.Close() }()

	identity := "test:shared:" + time.Now().Format("150405.000000000")
	ctx := context.Background()

	// Alternate between the "replicas": 2 tokens total, then both must refuse.
	results := []bool{}
	for i := 0; i < 4; i++ {
		limiter := replicaA
		if i%2 == 1 {
			limiter = replicaB
		}
		ok, _ := limiter.Allow(ctx, identity)
		results = append(results, ok)
	}
	want := []bool{true, true, false, false}
	for i := range want {
		if results[i] != want[i] {
			t.Fatalf("alternating across replicas gave %v, want %v: the budget is not shared", results, want)
		}
	}
}

// A bucket must expire, or Redis accumulates one key per credential for ever.
func TestRedisLimiterBucketExpires(t *testing.T) {
	url := testRedisURL(t)

	limiter, err := NewRedisLimiter(url, 10, 2, nil)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	defer func() { _ = limiter.Close() }()

	rdb, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	client := redis.NewClient(rdb)
	defer func() { _ = client.Close() }()

	identity := "test:ttl:" + time.Now().Format("150405.000000000")
	key := redisLimitKey(identity)
	if ok, _ := limiter.Allow(context.Background(), identity); !ok {
		t.Fatal("the first request was refused")
	}
	// A healthy Redis must never look like a cooling-down one.
	if limiter.Cooling() {
		t.Fatal("a successful call started a cooldown")
	}
	if limiter.Fallbacks() != 0 {
		t.Fatalf("a healthy call counted %d fallbacks", limiter.Fallbacks())
	}

	ttl, err := client.PTTL(context.Background(), key).Result()
	if err != nil {
		t.Fatalf("pttl: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("bucket %q has no expiry (%s): Redis would grow without bound", key, ttl)
	}
	if ttl > 5*time.Minute {
		t.Fatalf("bucket expiry %s is longer than the configured window", ttl)
	}
}

// TestRedisLimiterPerKeyOverride is AllowWith against the real script: the override
// has to reach the EVAL arguments, or a key issued with 2 rps would silently be
// limited at whatever the deployment was configured with.
func TestRedisLimiterPerKeyOverride(t *testing.T) {
	url := testRedisURL(t)

	// Service-wide values are intentionally much looser than the override, so an
	// ignored argument shows up as allowed requests rather than as a flaky boundary.
	limiter, err := NewRedisLimiter(url, 100, 50, nil)
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	defer func() { _ = limiter.Close() }()
	ctx := context.Background()

	identity := "test:override:" + time.Now().Format("150405.000000000")
	for i := 0; i < 2; i++ {
		if ok, _ := limiter.AllowWith(ctx, identity, 2, 2); !ok {
			t.Fatalf("request %d of a 2-token override was refused", i+1)
		}
	}
	ok, retry := limiter.AllowWith(ctx, identity, 2, 2)
	if ok {
		t.Fatal("the third request against a shared burst of 2 was allowed: the override did not reach the script")
	}
	if retry <= 0 || retry > time.Second {
		t.Fatalf("retry hint = %s, want the 500ms an override of 2 rps implies", retry)
	}

	// A different identity at the service-wide burst is untouched by that refusal.
	if ok, _ := limiter.AllowWith(ctx, identity+":other", 0, 0); !ok {
		t.Fatal("a second identity was refused by another key's bucket")
	}
}
