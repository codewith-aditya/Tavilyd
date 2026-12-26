package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/usage"
)

func usageTestServer(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{}
	}
	return &Server{cfg: cfg}
}

// The lifetime view keeps the original contract: "all-time", no window bounds,
// and credits_remaining derived from the all-time cap.
func TestUsageViewLifetime(t *testing.T) {
	srv := usageTestServer(t, &config.Config{CreditLimit: 100, RateLimitRPS: 2, RateLimitBurst: 10})
	snap := usage.Snapshot{
		Requests: 7, Searches: 5, Extracts: 1, Maps: 1, Crawls: 0, Research: 0,
		Credits: 42, TokensIn: 100, TokensOut: 900, LastUsed: 1_700_000_000,
	}
	view := srv.usageView(snap, usage.PeriodAll, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))

	if view["period"] != "all-time" {
		t.Fatalf("period = %v, want all-time", view["period"])
	}
	if _, ok := view["period_start"]; ok {
		t.Fatal("the lifetime view must not carry window bounds")
	}
	if view["credits"] != int64(42) || view["requests"] != int64(7) {
		t.Fatalf("counters wrong: %v", view)
	}
	if view["credit_limit"] != int64(100) {
		t.Fatalf("credit_limit = %v, want 100", view["credit_limit"])
	}
	if view["credits_remaining"] != int64(58) {
		t.Fatalf("credits_remaining = %v, want 58", view["credits_remaining"])
	}
	if view["quota_period"] != "all" {
		t.Fatalf("quota_period = %v", view["quota_period"])
	}
	rl, ok := view["rate_limit"].(map[string]any)
	if !ok || rl["burst"] != 10 {
		t.Fatalf("rate_limit missing: %v", view["rate_limit"])
	}
	if _, ok := view["last_used"]; !ok {
		t.Fatal("last_used should be rendered when it is set")
	}
	// The JSON shape must survive encoding (billing clients parse this).
	if _, err := json.Marshal(view); err != nil {
		t.Fatalf("view is not serialisable: %v", err)
	}
}

// A monthly view reports the label, the invoice window and the monthly cap.
func TestUsageViewMonth(t *testing.T) {
	srv := usageTestServer(t, &config.Config{
		CreditLimit: 1000, CreditLimitPeriod: "month", CreditLimitMonthly: 200,
	})
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	view := srv.usageView(usage.Snapshot{Credits: 150, Requests: 3}, "2026-12", now)

	if view["period"] != "2026-12" {
		t.Fatalf("period = %v, want 2026-12", view["period"])
	}
	if view["period_start"] != "2026-12-01T00:00:00Z" {
		t.Fatalf("period_start = %v", view["period_start"])
	}
	if view["period_end"] != "2027-01-01T00:00:00Z" {
		t.Fatalf("period_end = %v", view["period_end"])
	}
	if view["credit_limit"] != int64(200) {
		t.Fatalf("monthly limit = %v, want 200", view["credit_limit"])
	}
	if view["credits_remaining"] != int64(50) {
		t.Fatalf("credits_remaining = %v, want 50", view["credits_remaining"])
	}
	if view["quota_period"] != "month" || view["quota_period_label"] != "2026-12" {
		t.Fatalf("quota window misreported: %v / %v", view["quota_period"], view["quota_period_label"])
	}
}

// Over-quota must clamp at zero instead of returning a negative balance.
func TestUsageViewRemainingIsClamped(t *testing.T) {
	srv := usageTestServer(t, &config.Config{CreditLimit: 10})
	view := srv.usageView(usage.Snapshot{Credits: 25}, usage.PeriodAll, time.Now().UTC())
	if view["credits_remaining"] != int64(0) {
		t.Fatalf("credits_remaining = %v, want 0", view["credits_remaining"])
	}
}

// With no quota configured the field is explicitly null, not a fake number.
func TestUsageViewNoLimit(t *testing.T) {
	srv := usageTestServer(t, &config.Config{})
	view := srv.usageView(usage.Snapshot{Credits: 5}, usage.PeriodAll, time.Now().UTC())
	if view["credits_remaining"] != nil {
		t.Fatalf("credits_remaining = %v, want nil", view["credits_remaining"])
	}
	if view["credit_limit"] != int64(0) {
		t.Fatalf("credit_limit = %v, want 0", view["credit_limit"])
	}
}

func TestQuotaWindowSelection(t *testing.T) {
	all := usageTestServer(t, &config.Config{CreditLimit: 500})
	if period, limit := all.quotaWindow(); period != usage.PeriodAll || limit != 500 {
		t.Fatalf("default window = %q/%d", period, limit)
	}
	month := usageTestServer(t, &config.Config{
		CreditLimit: 500, CreditLimitPeriod: "month", CreditLimitMonthly: 50,
	})
	if period, limit := month.quotaWindow(); period != usage.PeriodMonth || limit != 50 {
		t.Fatalf("monthly window = %q/%d", period, limit)
	}
}

// A bad selector is a caller mistake, not a silent fallback to another bucket.
func TestUsageEndpointRejectsBadPeriod(t *testing.T) {
	env := newTestEnv(t, nil)
	for _, period := range []string{"yesterday", "2026-13", "2026-1"} {
		req := newUsageRequest(t, env.server.URL+"/usage?period="+period, testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("period %q => %d, want 400", period, resp.StatusCode)
		}
	}
	req := newUsageRequest(t, env.server.URL+"/usage?period=yesterday", testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad period => %d, want 400", resp.StatusCode)
	}
}

// The lifetime view stays reachable with no query string at all, so existing
// billing scripts keep working.
func TestUsageEndpointDefaultsToLifetime(t *testing.T) {
	env := newTestEnv(t, nil)
	req := newUsageRequest(t, env.server.URL+"/usage", testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /usage => %d", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["period"] != "all-time" {
		t.Fatalf("period = %v, want all-time", body["period"])
	}
	if _, ok := body["credits"]; !ok {
		t.Fatal("credits missing from the response")
	}
}

func newUsageRequest(t *testing.T, url, key string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return req
}
