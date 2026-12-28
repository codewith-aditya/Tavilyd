// Tests for the per-key rate limit carried by a key record.
//
// The feature has three seams that fail differently: the store must persist the two
// fields in every backend, the limiter must shape one bucket from the record instead
// of from the process configuration, and both must leave a key without an override
// exactly as it behaved before. The wire protocol is tested in internal/api, next to
// the handlers that own it.

package security

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// TestKeyStoreRateLimitRoundTrip covers persistence through the KeyBackend seam: what
// CreateWithRateLimit writes is what Load returns, and a key issued without an
// override reads back as the zero value rather than as somebody else's budget.
func TestKeyStoreRateLimitRoundTrip(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)

	token, rec, err := store.CreateWithRateLimit(ctx, "acme-batch", 0, KeyRateLimit{RPS: 2, Burst: 5})
	want(t, err == nil, "CreateWithRateLimit: %v", err)
	want(t, rec.RateLimitRPS == 2 && rec.RateLimitBurst == 5,
		"returned record = %+v, want the rate limit echoed back", rec)

	stored, ok := backend.snapshot()[rec.ID]
	want(t, ok, "the record never reached the backend")
	want(t, stored.RateLimitRPS == 2 && stored.RateLimitBurst == 5,
		"stored record = %+v, want rate_limit_rps 2 and rate_limit_burst 5", stored)

	// A second store over the same backend is what a restarted process, or another
	// replica, sees: the override has to survive that reload or the key would silently
	// start using the service-wide budget.
	reloaded := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	got, ok := reloaded.Lookup(ctx, token)
	want(t, ok, "the reloaded store did not authenticate the key it just read")
	want(t, got.RateLimitRPS == 2 && got.RateLimitBurst == 5,
		"reloaded record = %+v, want the override", got)

	// Create, the three-argument form, still issues a key that inherits everything.
	plainToken, plain, err := store.Create(ctx, "plain", 0)
	want(t, err == nil, "Create: %v", err)
	want(t, plain.RateLimitRPS == 0 && plain.RateLimitBurst == 0,
		"a key created without a budget carries %+v", plain)
	plainStored := backend.snapshot()[plain.ID]
	want(t, plainStored.RateLimitRPS == 0 && plainStored.RateLimitBurst == 0,
		"stored record = %+v, want no override", plainStored)
	// The creating store, not the reloaded one: that snapshot predates this key and a
	// one-minute TTL is exactly the window it trusts.
	want(t, store.Valid(ctx, plainToken), "the plain key is not valid")
}

// TestKeyRecordJSONCarriesRateLimit pins the storage format the Redis backend uses:
// a record is one JSON blob, so the field names are a compatibility surface for keys
// written by an older version (which simply have neither field).
func TestKeyRecordJSONCarriesRateLimit(t *testing.T) {
	raw, err := json.Marshal(KeyRecord{ID: "0123456789abcdef", Label: "acme", RateLimitRPS: 2.5, RateLimitBurst: 7})
	want(t, err == nil, "marshal: %v", err)
	for _, field := range []string{`"rate_limit_rps":2.5`, `"rate_limit_burst":7`} {
		want(t, strings.Contains(string(raw), field), "blob %s is missing %s", raw, field)
	}

	// A blob written before this feature has neither field and must decode to the
	// inheriting default, not to a rejection.
	var old KeyRecord
	want(t, json.Unmarshal([]byte(`{"id":"0123456789abcdef","label":"legacy","credit_limit":5}`), &old) == nil,
		"an old record no longer decodes")
	want(t, old.RateLimitRPS == 0 && old.RateLimitBurst == 0 && old.CreditLimit == 5,
		"an old record decoded to %+v, want the inherited budget and its credit limit", old)

	// Unset overrides are omitted, which keeps an old-style record byte-identical to
	// what it was before the fields existed.
	plain, err := json.Marshal(KeyRecord{ID: "0123456789abcdef", Label: "acme"})
	want(t, err == nil, "marshal: %v", err)
	want(t, !strings.Contains(string(plain), "rate_limit"), "an inheriting record carries %s", plain)
}

// TestKeyRateLimitValidate is the rule set the HTTP layer and the store share: what a
// caller may ask for, and the message that tells them why they cannot have it.
func TestKeyRateLimitValidate(t *testing.T) {
	cases := []struct {
		name  string
		limit KeyRateLimit
		// wantErr is the fragment the message has to name: the field, not the range,
		// because a caller reads the field name first.
		wantErr string
	}{
		{name: "zero inherits the service budget", limit: KeyRateLimit{}},
		{name: "rate only", limit: KeyRateLimit{RPS: 2}},
		{name: "rate and burst", limit: KeyRateLimit{RPS: 2, Burst: 5}},
		{name: "floor of both ranges", limit: KeyRateLimit{RPS: MinKeyRateLimitRPS, Burst: MinKeyRateLimitBurst}},
		{name: "ceiling of both ranges", limit: KeyRateLimit{RPS: MaxKeyRateLimitRPS, Burst: MaxKeyRateLimitBurst}},
		{name: "negative rate", limit: KeyRateLimit{RPS: -1}, wantErr: "rate_limit_rps"},
		{name: "not a number", limit: KeyRateLimit{RPS: math.NaN()}, wantErr: "rate_limit_rps"},
		{name: "infinite rate", limit: KeyRateLimit{RPS: math.Inf(1)}, wantErr: "rate_limit_rps"},
		{name: "rate below the floor", limit: KeyRateLimit{RPS: 0.01}, wantErr: "rate_limit_rps"},
		{name: "rate above the ceiling", limit: KeyRateLimit{RPS: 1000.5}, wantErr: "rate_limit_rps"},
		{name: "negative burst", limit: KeyRateLimit{RPS: 2, Burst: -1}, wantErr: "rate_limit_burst"},
		{name: "burst above the ceiling", limit: KeyRateLimit{RPS: 2, Burst: 10001}, wantErr: "rate_limit_burst"},
		{name: "burst without a rate", limit: KeyRateLimit{Burst: 5}, wantErr: "requires rate_limit_rps"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.limit.Validate()
			if tc.wantErr == "" {
				want(t, err == nil, "Validate(%+v) = %v, want nil", tc.limit, err)
				return
			}
			want(t, errors.Is(err, ErrKeyInvalid), "Validate(%+v) = %v, want an %v", tc.limit, err, ErrKeyInvalid)
			want(t, strings.Contains(err.Error(), tc.wantErr),
				"message %q does not name %q", err.Error(), tc.wantErr)
		})
	}
}

// TestKeyStoreRejectsUnenforceableRateLimit is the store refusing to write a budget a
// limiter could not honour, whatever the caller is: the handler validates too, but a
// second caller (a future admin CLI) must not be able to bypass the rule.
func TestKeyStoreRejectsUnenforceableRateLimit(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)

	_, rec, err := store.CreateWithRateLimit(ctx, "acme", 0, KeyRateLimit{RPS: 5000})
	want(t, errors.Is(err, ErrKeyInvalid), "CreateWithRateLimit above the ceiling = %v, want %v", err, ErrKeyInvalid)
	want(t, rec.ID == "", "a refused Create returned record %+v, want the zero value", rec)
	want(t, backend.saves.Load() == 0, "a refused Create wrote %d records, want 0", backend.saves.Load())
	want(t, len(backend.snapshot()) == 0, "storage holds %d records after a refused Create", len(backend.snapshot()))
}

// TestKeyStoreLookup covers the method authentication now calls: it returns the record
// itself (the limiter needs the override) with the same rules Valid had.
func TestKeyStoreLookup(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// A long TTL keeps every case on the snapshot: none of them may need a reload.
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	token, rec, err := store.CreateWithRateLimit(ctx, "acme", 0, KeyRateLimit{RPS: 3, Burst: 4})
	want(t, err == nil, "CreateWithRateLimit: %v", err)

	cases := []struct {
		name  string
		token string
		want  bool
	}{
		{name: "issued token", token: token, want: true},
		{name: "surrounding whitespace", token: " \t" + token + "\n", want: true},
		{name: "empty", token: ""},
		{name: "unknown token", token: "tvly-000000000000000000000000000000000000000000000000"},
		{name: "last digit changed", token: flipTail(token)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := store.Lookup(ctx, tc.token)
			want(t, ok == tc.want, "Lookup(%q) = %v, want %v", tc.token, ok, tc.want)
			if !tc.want {
				want(t, got.ID == "", "a failed Lookup returned record %+v", got)
				return
			}
			want(t, got.ID == rec.ID && got.RateLimitRPS == 3 && got.RateLimitBurst == 4,
				"Lookup returned %+v, want id %q with the override", got, rec.ID)
		})
	}

	// A revoked record is not a lookup: revocation has to win even though the record
	// still carries its budget.
	_, err = store.Revoke(ctx, rec.ID)
	want(t, err == nil, "Revoke: %v", err)
	_, ok := store.Lookup(ctx, token)
	want(t, !ok, "a revoked key was returned by Lookup")
}

// TestRateLimiterPerKeyBudget is the enforcement half: two keys with different limits
// must not affect each other, and a refusal must cost only the refused key's budget.
func TestRateLimiterPerKeyBudget(t *testing.T) {
	ctx := context.Background()
	// Generous service-wide values: any refusal below can only come from the override.
	limiter := NewRateLimiter(10, 20, time.Minute)

	for i := 0; i < 2; i++ {
		ok, _ := limiter.AllowWith(ctx, "key:a", 2, 2)
		want(t, ok, "request %d of a 2-token override for key:a was refused", i+1)
	}
	ok, retry := limiter.AllowWith(ctx, "key:a", 2, 2)
	want(t, !ok, "the third request against a burst of 2 was allowed")
	// 2 rps means one token every 500ms: a hint of zero or of minutes is a bug.
	want(t, retry > 0 && retry <= time.Second, "retry hint = %s, want a positive value under a second", retry)

	// Nothing above touched key:b's bucket, or the service-wide one.
	ok, _ = limiter.AllowWith(ctx, "key:b", 2, 2)
	want(t, ok, "key:b lost a token to key:a's refusal")
	ok, _ = limiter.Allow(ctx, "key:c")
	want(t, ok, "the service-wide bucket was spent by a per-key refusal")
}

// TestRateLimiterOverrideBurstInheritsGlobal pins the half-override: a caller who
// only cares about the sustained rate keeps the deployment's burst instead of ending up
// with a one-token bucket.
func TestRateLimiterOverrideBurstInheritsGlobal(t *testing.T) {
	ctx := context.Background()
	// Refill is effectively frozen, so the only tokens available are the burst.
	limiter := NewRateLimiter(0.001, 3, time.Minute)

	for i := 0; i < 3; i++ {
		ok, _ := limiter.AllowWith(ctx, "key:rate-only", 5, 0)
		want(t, ok, "request %d of an inherited burst of 3 was refused", i+1)
	}
	ok, _ := limiter.AllowWith(ctx, "key:rate-only", 5, 0)
	want(t, !ok, "the inherited burst allowed a fourth request")
}

// TestRateLimiterOverrideWorksWhenGlobalDisabled is why the middleware checks the
// override before Enabled(): RATE_LIMIT_RPS=0 turns the service-wide bucket off, and a
// key that was issued with its own budget must still be limited.
func TestRateLimiterOverrideWorksWhenGlobalDisabled(t *testing.T) {
	ctx := context.Background()
	limiter := NewRateLimiter(0, 1, time.Minute)
	want(t, !limiter.Enabled(), "rps=0 still reports Enabled")

	for i := 0; i < 5; i++ {
		ok, _ := limiter.Allow(ctx, "key:plain")
		want(t, ok, "the disabled service-wide limiter refused request %d", i+1)
	}

	for i := 0; i < 2; i++ {
		ok, _ := limiter.AllowWith(ctx, "key:enterprise", 2, 2)
		want(t, ok, "request %d of the override was refused while the global bucket was off", i+1)
	}
	if ok, _ := limiter.AllowWith(ctx, "key:enterprise", 2, 2); ok {
		t.Fatal("a key with its own budget was unlimited because the service-wide limiter is off")
	}
	// And the override did not switch the service-wide budget back on.
	if ok, _ := limiter.Allow(ctx, "key:plain"); !ok {
		t.Fatal("a per-key override re-enabled the service-wide bucket")
	}
}

// TestRateLimiterOverrideReplacesChangedBucket covers the only way one identity can be
// asked about with two different limits: a changed configuration. The bucket has to
// follow the new shape, not silently keep the old one.
func TestRateLimiterOverrideReplacesChangedBucket(t *testing.T) {
	ctx := context.Background()
	limiter := NewRateLimiter(10, 20, time.Minute)

	ok, _ := limiter.AllowWith(ctx, "key:a", 2, 1)
	want(t, ok, "first request refused")
	if ok, _ := limiter.AllowWith(ctx, "key:a", 2, 1); ok {
		t.Fatal("the burst of 1 allowed a second request")
	}

	// The same identity, now issued a burst of 3: it gets the new bucket instead of
	// inheriting an exhausted one.
	for i := 0; i < 3; i++ {
		ok, _ := limiter.AllowWith(ctx, "key:a", 2, 3)
		want(t, ok, "request %d against the new burst of 3 was refused", i+1)
	}
}

// TestRateLimiterAllowWithZeroFallsBackToServiceBudget keeps AllowWith honest for a
// limiter asked about a key without an override: it is Allow, not "unlimited".
func TestRateLimiterAllowWithZeroFallsBackToServiceBudget(t *testing.T) {
	ctx := context.Background()
	limiter := NewRateLimiter(0.001, 2, time.Minute)

	for i := 0; i < 2; i++ {
		ok, _ := limiter.AllowWith(ctx, "key:plain", 0, 0)
		want(t, ok, "request %d of the service-wide burst of 2 was refused", i+1)
	}
	if ok, _ := limiter.AllowWith(ctx, "key:plain", 0, 0); ok {
		t.Fatal("AllowWith with rps 0 was unlimited instead of inheriting the service-wide burst")
	}
}
