// Tests for the per-key rate limit as it reaches the wire: POST /keys carries it,
// GET /keys shows it, and the limiter middleware enforces it against the key the
// request authenticated with.
//
// Everything runs through srv.Router() with the real local limiter over the real key
// store, because the bug this feature invites is not in either half alone: it is the
// middleware reading the service-wide bucket for a key that has its own.

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
)

// usagePing is the cheapest authenticated route in the router: with no usage store
// wired it answers 200 without touching a backend, so a 429 can only have come from
// the middleware the test is about.
const (
	usagePath       = "/usage"
	rateLimitedBody = "Rate limit exceeded"
)

// createKeyBody issues a key from an explicit body and decodes the 201.
func createKeyBody(t *testing.T, env *keyServer, body string) createKeyResponse {
	t.Helper()
	rec := env.do(t, http.MethodPost, "/keys", body, keyAdminSecret)
	requireKeyStatus(t, rec, http.StatusCreated)
	var out createKeyResponse
	decodeKeyBody(t, rec, &out)
	if out.ID == "" || out.Key == "" {
		t.Fatalf("POST /keys returned an incomplete record: %s", rec.Body.String())
	}
	return out
}

// callWith sends one authenticated customer request and returns the recorder.
func callWith(t *testing.T, env *keyServer, token string) *httptest.ResponseRecorder {
	t.Helper()
	return env.do(t, http.MethodGet, usagePath, "", token)
}

// scrape renders the Prometheus exposition for a metrics set, so the test reads the
// counter the operator would read.
func scrape(t *testing.T, m *observability.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scraping /metrics returned %d", rec.Code)
	}
	return rec.Body.String()
}

// TestKeyRateLimitEnforcedPerKey is the whole feature end to end: a key issued with
// 2 rps / burst 2 gets exactly two requests, the refusal carries the standard 429
// envelope plus Retry-After, a key without an override is unaffected, and both
// records report what they were issued with.
func TestKeyRateLimitEnforcedPerKey(t *testing.T) {
	metrics := observability.NewMetrics()
	env := newKeyServer(t, keyServerOpts{
		// Generous service-wide values: any refusal below comes from the key's own
		// budget rather than from the deployment limit.
		limiter: security.NewRateLimiter(10, 20, time.Minute),
		metrics: metrics,
	})

	limited := createKeyBody(t, env, `{"label":"acme-batch","rate_limit_rps":2,"rate_limit_burst":2}`)
	if limited.RateLimitRPS != 2 || limited.RateLimitBurst != 2 {
		t.Fatalf("201 echoed %v/%d, want the 2/2 that was requested", limited.RateLimitRPS, limited.RateLimitBurst)
	}

	plain := createKeyBody(t, env, `{"label":"acme-default"}`)
	// Omitted when zero: the field being present has to mean "this key differs".
	rawPlain, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(rawPlain), "rate_limit") {
		t.Fatalf("a key without an override echoes %s", rawPlain)
	}

	for i := 0; i < 2; i++ {
		if rec := callWith(t, env, limited.Key); rec.Code != http.StatusOK {
			t.Fatalf("request %d inside the burst of 2 = %d, want 200: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	refused := callWith(t, env, limited.Key)
	requireKeyStatus(t, refused, http.StatusTooManyRequests)
	// The envelope is the one every other error uses, plus the retry hint.
	body := decodeKeyError(t, refused)
	if body.Detail.Error != rateLimitedBody {
		t.Fatalf("error = %q, want %q", body.Detail.Error, rateLimitedBody)
	}
	if body.Detail.RequestID == "" {
		t.Fatal("the 429 envelope carries no request_id")
	}
	if got := refused.Header().Get("Retry-After"); got == "" || got == "0" {
		t.Fatalf("Retry-After = %q, want a positive number of seconds", got)
	}

	// The other key kept its own budget: this is the "two keys must not affect each
	// other" half of the feature.
	for i := 0; i < 3; i++ {
		if rec := callWith(t, env, plain.Key); rec.Code != http.StatusOK {
			t.Fatalf("the default key was refused request %d at %d: another key's limit leaked into it", i+1, rec.Code)
		}
	}

	// The listing shows the override on the key that has one, and nothing on the key
	// that inherits.
	listed := env.do(t, http.MethodGet, "/keys", "", keyAdminSecret)
	requireKeyStatus(t, listed, http.StatusOK)
	var list keyListResponse
	decodeKeyBody(t, listed, &list)
	seen := map[string]keyView{}
	for _, view := range list.Keys {
		seen[view.ID] = view
	}
	if got := seen[limited.ID]; got.RateLimitRPS != 2 || got.RateLimitBurst != 2 {
		t.Fatalf("GET /keys shows %v/%d for the limited key, want 2/2", got.RateLimitRPS, got.RateLimitBurst)
	}
	if got := seen[plain.ID]; got.RateLimitRPS != 0 || got.RateLimitBurst != 0 {
		t.Fatalf("GET /keys shows %v/%d for the inheriting key, want 0/0", got.RateLimitRPS, got.RateLimitBurst)
	}

	// One refusal, counted twice on purpose: the service-wide counter keeps the
	// existing dashboards working, the per-key one is how an operator finds the key
	// that is too tight.
	exposition := scrape(t, metrics)
	for _, want := range []string{"tavilyd_rate_limited_total 1", "tavilyd_per_key_rate_limited_total 1"} {
		if !strings.Contains(exposition, want) {
			t.Fatalf("metrics do not contain %q:\n%s", want, exposition)
		}
	}
}

// TestKeyRateLimitInheritsServiceBudget pins the "0 = inherit" rule: a key issued
// without an override is limited by RATE_LIMIT_RPS/RATE_LIMIT_BURST, and its refusals
// do not touch a key that has a budget of its own.
func TestKeyRateLimitInheritsServiceBudget(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{
		// Refill is effectively frozen, so burst is the only thing the assertions can
		// see - and it is the observable half of "inherited the service budget".
		limiter: security.NewRateLimiter(0.001, 2, time.Minute),
	})

	inheriting := createKeyBody(t, env, `{"label":"acme-inherit"}`)
	override := createKeyBody(t, env, `{"label":"acme-own","rate_limit_rps":5,"rate_limit_burst":2}`)

	for i := 0; i < 2; i++ {
		if rec := callWith(t, env, inheriting.Key); rec.Code != http.StatusOK {
			t.Fatalf("request %d inside the inherited burst of 2 = %d, want 200", i+1, rec.Code)
		}
	}
	requireKeyStatus(t, callWith(t, env, inheriting.Key), http.StatusTooManyRequests)

	// The key with its own bucket never shared the inherited one.
	for i := 0; i < 2; i++ {
		if rec := callWith(t, env, override.Key); rec.Code != http.StatusOK {
			t.Fatalf("request %d against the key's own burst = %d, want 200", i+1, rec.Code)
		}
	}
}

// TestKeyRateLimitWhenServiceLimitDisabled is the enterprise scenario the override
// exists for: RATE_LIMIT_RPS=0 turns the service-wide bucket off, and a key issued with
// its own budget still gets one.
func TestKeyRateLimitWhenServiceLimitDisabled(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{
		limiter: security.NewRateLimiter(0, 1, time.Minute), // the documented off switch
	})

	plain := createKeyBody(t, env, `{"label":"acme-unlimited"}`)
	limited := createKeyBody(t, env, `{"label":"acme-own","rate_limit_rps":2,"rate_limit_burst":2}`)

	for i := 0; i < 5; i++ {
		if rec := callWith(t, env, plain.Key); rec.Code != http.StatusOK {
			t.Fatalf("request %d was limited while RATE_LIMIT_RPS=0: %d", i+1, rec.Code)
		}
	}

	for i := 0; i < 2; i++ {
		if rec := callWith(t, env, limited.Key); rec.Code != http.StatusOK {
			t.Fatalf("request %d inside the key's own burst = %d, want 200", i+1, rec.Code)
		}
	}
	requireKeyStatus(t, callWith(t, env, limited.Key), http.StatusTooManyRequests)
}

// TestKeyCreateValidatesRateLimit covers the two fields a caller can get wrong. A
// rejected request must not reach the store, so the listing is checked at the end.
func TestKeyCreateValidatesRateLimit(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{})

	cases := []struct {
		name, body, wantErr string
		want                int
	}{
		{
			name: "negative rate", body: `{"label":"a","rate_limit_rps":-1}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_rps must be between 0.1 and 1000",
		},
		{
			name: "rate below the floor", body: `{"label":"a","rate_limit_rps":0.05}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_rps must be between 0.1 and 1000",
		},
		{
			name: "rate above the ceiling", body: `{"label":"a","rate_limit_rps":1000.5}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_rps must be between 0.1 and 1000",
		},
		{
			name: "absurd rate", body: `{"label":"a","rate_limit_rps":1000000}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_rps must be between 0.1 and 1000",
		},
		{
			name: "negative burst", body: `{"label":"a","rate_limit_rps":2,"rate_limit_burst":-1}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_burst must be between 1 and 10000",
		},
		{
			name: "burst above the ceiling", body: `{"label":"a","rate_limit_rps":2,"rate_limit_burst":10001}`,
			want: http.StatusBadRequest, wantErr: "rate_limit_burst must be between 1 and 10000",
		},
		{
			name: "burst without a rate", body: `{"label":"a","rate_limit_burst":5}`,
			want: http.StatusBadRequest, wantErr: "requires rate_limit_rps",
		},
		{
			name: "floor of both ranges", body: `{"label":"a","rate_limit_rps":0.1,"rate_limit_burst":1}`,
			want: http.StatusCreated,
		},
		{
			name: "ceiling of both ranges", body: `{"label":"a","rate_limit_rps":1000,"rate_limit_burst":10000}`,
			want: http.StatusCreated,
		},
		{
			name: "rate without a burst inherits the service burst", body: `{"label":"a","rate_limit_rps":3}`,
			want: http.StatusCreated,
		},
		{
			// An explicit zero is the documented way to say "inherit", so it is not a
			// validation error - it is the default spelled out.
			name: "explicit zeros", body: `{"label":"a","rate_limit_rps":0,"rate_limit_burst":0}`,
			want: http.StatusCreated,
		},
	}
	created := 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(t, http.MethodPost, "/keys", tc.body, keyAdminSecret)
			requireKeyStatus(t, rec, tc.want)
			if tc.want == http.StatusCreated {
				created++
				return
			}
			if got := decodeKeyError(t, rec).Detail.Error; !strings.Contains(got, tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", got, tc.wantErr)
			}
		})
	}

	// Exactly the accepted bodies became keys: a rejected limit must not consume a
	// MAX_API_KEYS slot or leave a record nobody can enforce.
	listed := env.do(t, http.MethodGet, "/keys", "", keyAdminSecret)
	requireKeyStatus(t, listed, http.StatusOK)
	var list keyListResponse
	decodeKeyBody(t, listed, &list)
	if list.Count != created {
		t.Fatalf("GET /keys reports %d keys, want the %d accepted bodies", list.Count, created)
	}
}
