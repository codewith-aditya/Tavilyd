package api

// Tests for the CSV export of GET /usage.
//
// The handler runs against a fake UsageStore, so these are real handler tests -
// routing, authentication, query validation, headers, body - without a Redis. What
// the fake cannot prove (that Redis returns these numbers) is the usage package's
// own test, and the numbers themselves are the same ones the JSON view shows.

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/security"
	"github.com/astralabs/tavilyd/internal/usage"
)

// fakeUsageStore answers SnapshotPeriod from a map. It records what was asked for,
// which is how the tests prove the handler reads exactly the windows it exports.
type fakeUsageStore struct {
	snaps  map[string]usage.Snapshot
	err    error
	asked  []string
	record int
}

func (f *fakeUsageStore) Record(context.Context, string, usage.Delta) error {
	f.record++
	return nil
}

func (f *fakeUsageStore) SnapshotPeriod(_ context.Context, _ string, label string) (usage.Snapshot, error) {
	f.asked = append(f.asked, label)
	if f.err != nil {
		return usage.Snapshot{}, f.err
	}
	return f.snaps[label], nil
}

func (f *fakeUsageStore) SaveFeedback(context.Context, string, []byte, time.Duration) error {
	return nil
}

// csvServer builds just enough Server for the usage handler: a config for the quota
// window and a store. Auth stays nil, which is the documented "auth disabled"
// configuration, and the caller identity comes from the request context.
func csvServer(store UsageStore, cfg *config.Config) *Server {
	if cfg == nil {
		cfg = &config.Config{}
	}
	return &Server{cfg: cfg, usage: store}
}

// doUsage issues a GET /usage request with an authenticated identity and returns the
// recorder.
func doUsage(t *testing.T, srv *Server, query, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/usage"+query, nil)
	if token != "" {
		req = req.WithContext(WithAPIKey(req.Context(), token))
	}
	rec := httptest.NewRecorder()
	srv.HandleUsage(rec, req)
	return rec
}

// parseCSV turns a response body into rows, failing the test on a malformed file.
func parseCSV(t *testing.T, rec *httptest.ResponseRecorder) [][]string {
	t.Helper()
	rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
	if err != nil {
		t.Fatalf("response is not valid CSV: %v\n%s", err, rec.Body.String())
	}
	return rows
}

// column finds a column by name in the header row and returns its index.
func column(t *testing.T, header []string, name string) int {
	t.Helper()
	for i, col := range header {
		if col == name {
			return i
		}
	}
	t.Fatalf("column %q missing from header %v", name, header)
	return -1
}

const csvToken = "tvly-0123456789abcdef0123456789abcdef0123456789abcdef"

func TestUsageCSVLifetime(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{
		usage.PeriodAll: {
			Requests: 9, Searches: 6, Extracts: 2, Maps: 1, Crawls: 0, Research: 0,
			Credits: 30, TokensIn: 100, TokensOut: 900, LastUsed: 1_766_000_000,
		},
	}}
	srv := csvServer(store, &config.Config{CreditLimit: 100})

	rec := doUsage(t, srv, "?format=csv", csvToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename="tavilyd-usage-all.csv"`; got != want {
		t.Fatalf("Content-Disposition = %q, want %q", got, want)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}

	rows := parseCSV(t, rec)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want a header and one lifetime row: %v", len(rows), rows)
	}
	header := rows[0]
	if strings.Join(header, ",") != strings.Join(usageCSVHeader, ",") {
		t.Fatalf("header = %v, want %v", header, usageCSVHeader)
	}
	row := rows[1]
	if got := row[column(t, header, "period")]; got != "all-time" {
		t.Fatalf("period = %q, want all-time", got)
	}
	// The lifetime bucket has no window, and saying "0001-01-01" instead would be a
	// lie a spreadsheet would happily chart.
	if got := row[column(t, header, "period_start")]; got != "" {
		t.Fatalf("period_start = %q, want empty for the lifetime row", got)
	}
	if got := row[column(t, header, "requests")]; got != "9" {
		t.Fatalf("requests = %q", got)
	}
	if got := row[column(t, header, "credits")]; got != "30" {
		t.Fatalf("credits = %q", got)
	}
	if got := row[column(t, header, "credits_remaining")]; got != "70" {
		t.Fatalf("credits_remaining = %q, want 70", got)
	}
	if got := row[column(t, header, "quota_period")]; got != "all" {
		t.Fatalf("quota_period = %q", got)
	}
	if got := row[column(t, header, "last_used")]; !strings.HasPrefix(got, "2025-") && !strings.HasPrefix(got, "2026-") {
		t.Fatalf("last_used = %q, want RFC3339", got)
	}
	if len(store.asked) != 1 || store.asked[0] != usage.PeriodAll {
		t.Fatalf("store was asked for %v, want one lifetime read", store.asked)
	}
}

// The export must identify the key without exporting the key.
func TestUsageCSVNeverContainsTheToken(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{usage.PeriodAll: {Requests: 1}}}
	srv := csvServer(store, nil)

	rec := doUsage(t, srv, "?format=csv", csvToken)
	body := rec.Body.String()
	if strings.Contains(body, csvToken) {
		t.Fatalf("the export contains the raw API key:\n%s", body)
	}
	fingerprint := security.Fingerprint(csvToken)
	if !strings.Contains(body, fingerprint) {
		t.Fatalf("the export does not identify the key by fingerprint %q:\n%s", fingerprint, body)
	}
	// The secret part of the token must not appear even without its prefix.
	if secret := strings.TrimPrefix(csvToken, "tvly-"); strings.Contains(body, secret) {
		t.Fatalf("the export leaked the key secret:\n%s", body)
	}
}

func TestUsageCSVMonthWindow(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{
		"2026-11": {Requests: 4, Searches: 2, Credits: 2, LastUsed: 1_764_000_000},
	}}
	srv := csvServer(store, &config.Config{CreditLimit: 1000, CreditLimitPeriod: "month", CreditLimitMonthly: 500})

	rec := doUsage(t, srv, "?period=2026-11&format=csv", csvToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename="tavilyd-usage-2026-11.csv"`; got != want {
		t.Fatalf("filename = %q, want %q", got, want)
	}
	rows := parseCSV(t, rec)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want header + one month", rows)
	}
	header, row := rows[0], rows[1]
	if got := row[column(t, header, "period")]; got != "2026-11" {
		t.Fatalf("period = %q", got)
	}
	if got := row[column(t, header, "period_start")]; got != "2026-11-01T00:00:00Z" {
		t.Fatalf("period_start = %q", got)
	}
	if got := row[column(t, header, "period_end")]; got != "2026-12-01T00:00:00Z" {
		t.Fatalf("period_end = %q", got)
	}
	if got := row[column(t, header, "credit_limit")]; got != "500" {
		t.Fatalf("credit_limit = %q, want the monthly cap", got)
	}
	// A past month is not the enforced window, so it has no allowance to report.
	if got := row[column(t, header, "credits_remaining")]; got != "" {
		t.Fatalf("credits_remaining = %q, want empty for a month outside the quota window", got)
	}
}

// A monthly quota does report a remainder on the month it is enforced over.
func TestUsageCSVCurrentMonthCarriesRemaining(t *testing.T) {
	label := time.Now().UTC().Format("2006-01")
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{label: {Credits: 120}}}
	srv := csvServer(store, &config.Config{CreditLimitPeriod: "month", CreditLimitMonthly: 200})

	rec := doUsage(t, srv, "?period=month&format=csv", csvToken)
	rows := parseCSV(t, rec)
	header, row := rows[0], rows[1]
	if got := row[column(t, header, "period")]; got != label {
		t.Fatalf("period = %q, want %q", got, label)
	}
	if got := row[column(t, header, "credits_remaining")]; got != "80" {
		t.Fatalf("credits_remaining = %q, want 80", got)
	}
}

func TestUsageCSVRangeAndTotals(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{
		"2026-01": {Requests: 1, Searches: 1, Credits: 1, TokensIn: 10, TokensOut: 100, LastUsed: 1_767_225_600},
		"2026-02": {Requests: 2, Searches: 0, Extracts: 2, Credits: 3, TokensIn: 20, TokensOut: 200},
		"2026-03": {Requests: 4, Searches: 3, Credits: 5, TokensIn: 40, TokensOut: 400},
	}}
	srv := csvServer(store, nil)

	rec := doUsage(t, srv, "?format=csv&from=2026-01&to=2026-03", csvToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename="tavilyd-usage-2026-01_2026-03.csv"`; got != want {
		t.Fatalf("filename = %q, want %q", got, want)
	}
	if strings.Join(store.asked, ",") != "2026-01,2026-02,2026-03" {
		t.Fatalf("store was asked for %v, want the three months in order", store.asked)
	}

	rows := parseCSV(t, rec)
	if len(rows) != 5 { // header + 3 months + total
		t.Fatalf("got %d rows, want 5: %v", len(rows), rows)
	}
	header := rows[0]
	if got := rows[1][column(t, header, "period")]; got != "2026-01" {
		t.Fatalf("first month = %q, want oldest first", got)
	}
	total := rows[4]
	if got := total[column(t, header, "period")]; got != usageTotalLabel {
		t.Fatalf("last row is %q, want %q", got, usageTotalLabel)
	}
	sums := map[string]string{
		"requests":   "7",
		"searches":   "4",
		"extracts":   "2",
		"credits":    "9",
		"tokens_in":  "70",
		"tokens_out": "700",
	}
	for col, want := range sums {
		if got := total[column(t, header, col)]; got != want {
			t.Fatalf("total %s = %q, want %q", col, got, want)
		}
	}
	// The total line is a sum, not a window and not a cap: no bounds, no allowance,
	// and no credit limit that a reader could mistake for "the range had this cap".
	for _, col := range []string{"period_start", "period_end", "credit_limit", "credits_remaining"} {
		if got := total[column(t, header, col)]; got != "" {
			t.Fatalf("total %s = %q, want empty", col, got)
		}
	}
	if got := total[column(t, header, "last_used")]; got != "2026-01-01T00:00:00Z" {
		t.Fatalf("total last_used = %q, want the newest activity in the range", got)
	}
}

// A single month needs no summary row: one period, one line, nothing to add up.
func TestUsageCSVRangeOfOneHasNoTotal(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{"2026-05": {Requests: 3}}}
	srv := csvServer(store, nil)

	rec := doUsage(t, srv, "?format=csv&from=2026-05&to=2026-05", csvToken)
	rows := parseCSV(t, rec)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want header + one month: %v", len(rows), rows)
	}
}

func TestUsageCSVQueryValidation(t *testing.T) {
	future := time.Now().UTC().AddDate(0, 1, 0).Format("2006-01")
	cases := []struct {
		name, query, want string
	}{
		{"unknown format", "?format=xml", "format must be one of: json, csv"},
		{"both selectors", "?format=csv&period=month&from=2026-01&to=2026-02", "use either period or from/to, not both"},
		{"missing from", "?format=csv&to=2026-02", "from and to are both required"},
		{"missing to", "?format=csv&from=2026-01", "from and to are both required"},
		{"bad from", "?format=csv&from=2026&to=2026-02", "from must be YYYY-MM"},
		{"bad to", "?format=csv&from=2026-01&to=January", "to must be YYYY-MM"},
		{"reversed", "?format=csv&from=2026-03&to=2026-02", "to must not be earlier than from"},
		{"future", "?format=csv&from=" + future + "&to=" + future, "to must not be in the future"},
		{"too long", "?format=csv&from=2020-01&to=2026-01", "at most 24 months"},
		{"bad period", "?format=csv&period=last-year", "period must be one of"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := csvServer(&fakeUsageStore{}, nil)
			rec := doUsage(t, srv, tc.query, csvToken)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("body = %s, want it to mention %q", rec.Body.String(), tc.want)
			}
			if ct := rec.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/csv") {
				t.Fatalf("a rejected export still claimed to be CSV: %q", ct)
			}
		})
	}
}

// Without a store every counter reads zero, and a zeroed invoice looks like
// "nothing to pay". Refusing is the honest answer.
func TestUsageCSVWithoutStore(t *testing.T) {
	srv := csvServer(nil, nil)
	rec := doUsage(t, srv, "?format=csv", csvToken)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
}

func TestUsageCSVStoreFailure(t *testing.T) {
	store := &fakeUsageStore{err: errors.New("redis is down")}
	srv := csvServer(store, nil)
	rec := doUsage(t, srv, "?format=csv&period=2026-11", csvToken)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "redis is down") {
		t.Fatalf("the driver error leaked to the caller: %s", rec.Body.String())
	}
}

// format=json must stay byte-for-byte the old shape, and the default must not
// change either: a client that omits the parameter is the common case.
func TestUsageJSONIsNotTouchedByTheExport(t *testing.T) {
	store := &fakeUsageStore{snaps: map[string]usage.Snapshot{
		usage.PeriodAll: {Requests: 2, Credits: 5},
	}}
	srv := csvServer(store, &config.Config{CreditLimit: 50})

	for _, query := range []string{"", "?format=json", "?period=all"} {
		rec := doUsage(t, srv, query, csvToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: status = %d", query, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%q: Content-Type = %q, want JSON", query, ct)
		}
		body, err := io.ReadAll(rec.Body)
		if err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		for _, want := range []string{`"period":"all-time"`, `"credits":5`, `"requests":2`, `"credits_remaining":45`} {
			if !strings.Contains(string(body), want) {
				t.Fatalf("%q: body is missing %s: %s", query, want, body)
			}
		}
	}
}

// parseUsageRange is small but it is the only thing standing between a typo and a
// thousand Redis reads, so it is exercised on its own as well.
func TestParseUsageRange(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)

	labels, err := parseUsageRange("2026-01", "2026-03", now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Join(labels, ",") != "2026-01,2026-02,2026-03" {
		t.Fatalf("labels = %v", labels)
	}

	// The cap is inclusive: 24 months pass, 25 do not.
	if _, err := parseUsageRange("2024-12", "2026-11", now); err != nil {
		t.Fatalf("a 24-month range was rejected: %v", err)
	}
	if _, err := parseUsageRange("2024-11", "2026-11", now); err == nil {
		t.Fatal("a 25-month range was accepted")
	}
	// December of the current year is allowed, January of the next is not.
	if _, err := parseUsageRange("2026-12", "2026-12", now); err != nil {
		t.Fatalf("the current month was rejected: %v", err)
	}
	if _, err := parseUsageRange("2026-12", "2027-01", now); err == nil {
		t.Fatal("next month was accepted")
	}
}

// usageFormat is the gate in front of both shapes; whitespace and case are what a
// shell-quoted query string actually contains.
func TestUsageFormat(t *testing.T) {
	cases := map[string]string{
		"":          usageFormatJSON,
		"json":      usageFormatJSON,
		" JSON ":    usageFormatJSON,
		"csv":       usageFormatCSV,
		"CSV":       usageFormatCSV,
		"text/csv":  usageFormatCSV,
		" text/csv": usageFormatCSV,
	}
	for raw, want := range cases {
		got, err := usageFormat(raw)
		if err != nil || got != want {
			t.Fatalf("usageFormat(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"xml", "csv2", "application/json"} {
		if _, err := usageFormat(raw); err == nil {
			t.Fatalf("usageFormat(%q) accepted an unknown format", raw)
		}
	}
}
