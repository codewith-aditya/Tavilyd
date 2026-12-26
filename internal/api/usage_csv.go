package api

// CSV export for GET /usage.
//
// The JSON view answers "what have I used so far". An invoice answers a different
// question: "what do I owe for these months", and that is a spreadsheet, not a
// JSON document. The monthly counters already exist (every request writes the
// lifetime bucket and the month bucket in one pipeline), so the export is a
// projection, not a new measurement.
//
// Decisions worth stating, because each one is a thing a billing integration will
// notice:
//
//   - The identity column is the key *fingerprint* (the same 16 hex characters
//     `GET /keys` shows), never the token. An exported invoice ends up in email,
//     shared drives and support tickets; a credential must not travel with it.
//   - One row per period, plus a `total` row for a range. Yearly invoices need
//     twelve lines and a sum, and computing that sum in every consumer is a way to
//     get a different answer in each one.
//   - A range is capped at maxUsageRangeMonths. Each row is one Redis read, so an
//     unbounded `from` would let a caller turn one cheap request into thousands.
//   - Ranges are CSV only. The JSON shape is a single object that clients already
//     parse, and quietly changing it to an array would break them; `period` stays
//     the JSON selector, `from`/`to` the CSV one.
//   - Columns are fixed and ordered. A consumer keys off positions or the header
//     row; either way the order must not depend on what happens to be non-zero.
//   - The content is numbers and dates, plus one hex id, so CSV injection (a field
//     starting with "=" or "+") is not possible here. If a label is ever added to
//     this export it has to be sanitised first.

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
	"github.com/astralabs/tavilyd/internal/usage"
)

const (
	// usageFormatJSON is the default and the pre-existing behaviour.
	usageFormatJSON = "json"
	// usageFormatCSV is the invoice export.
	usageFormatCSV = "csv"

	// maxUsageRangeMonths bounds a `from`/`to` export. Two years is enough for any
	// invoice someone actually sends, and it keeps the number of Redis reads behind
	// one authenticated request bounded.
	maxUsageRangeMonths = 24

	// usageCSVFilenamePrefix keeps downloads together in a folder.
	usageCSVFilenamePrefix = "tavilyd-usage"

	// usageTotalLabel marks the summary row of a range export.
	usageTotalLabel = "total"
)

// usageCSVHeader is the column order. Adding a column is append-only: a consumer
// that reads by index keeps working, and one that reads by name sees the new field.
var usageCSVHeader = []string{
	"period",
	"period_start",
	"period_end",
	"key_id",
	"requests",
	"searches",
	"extracts",
	"maps",
	"crawls",
	"research",
	"credits",
	"tokens_in",
	"tokens_out",
	"last_used",
	"quota_period",
	"credit_limit",
	"credits_remaining",
}

// usageCSVRow is one line of the export. Empty strings mean "not applicable"
// rather than zero: a lifetime row has no window, and a row outside the enforced
// quota window has no remaining allowance to report.
type usageCSVRow struct {
	period           string
	periodStart      string
	periodEnd        string
	keyID            string
	requests         int64
	searches         int64
	extracts         int64
	maps             int64
	crawls           int64
	research         int64
	credits          int64
	tokensIn         int64
	tokensOut        int64
	lastUsed         string
	quotaPeriod      string
	creditLimit      string
	creditsRemaining string
}

// fields renders the row in header order.
func (row usageCSVRow) fields() []string {
	return []string{
		row.period,
		row.periodStart,
		row.periodEnd,
		row.keyID,
		strconv.FormatInt(row.requests, 10),
		strconv.FormatInt(row.searches, 10),
		strconv.FormatInt(row.extracts, 10),
		strconv.FormatInt(row.maps, 10),
		strconv.FormatInt(row.crawls, 10),
		strconv.FormatInt(row.research, 10),
		strconv.FormatInt(row.credits, 10),
		strconv.FormatInt(row.tokensIn, 10),
		strconv.FormatInt(row.tokensOut, 10),
		row.lastUsed,
		row.quotaPeriod,
		row.creditLimit,
		row.creditsRemaining,
	}
}

// usageFormat validates ?format=. An unknown value is a 400 rather than a silent
// fallback, because a client that asked for CSV and got JSON would parse garbage.
func usageFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return usageFormatJSON, nil
	case usageFormatJSON:
		return usageFormatJSON, nil
	case usageFormatCSV, "text/csv":
		return usageFormatCSV, nil
	default:
		return "", fmt.Errorf("format must be one of: json, csv")
	}
}

// usageKeyID is the identity written into the export.
//
// The request context holds the raw credential (that is what the rate limiter and
// the counters use), and the fingerprint is derived from it here so the file that
// leaves the process never contains the secret itself.
func usageKeyID(r *http.Request) string {
	key := APIKeyFromContext(r.Context())
	if key == "" || key == "anonymous" {
		return "anonymous"
	}
	return security.Fingerprint(key)
}

// periodDisplay is how a label is shown to a human: the lifetime bucket reads
// "all-time" in the JSON view, so the CSV says the same thing.
func periodDisplay(label string) string {
	if label == usage.PeriodAll {
		return "all-time"
	}
	return label
}

// usageCSVRows projects snapshots into invoice rows.
//
// quotaPeriod/creditLimit come from the configuration and describe the window the
// quota is actually enforced over. credits_remaining is filled only on the row
// whose window is that same window: for a monthly quota, every month has its own
// remaining allowance, but for a lifetime quota only the all-time row does.
func (s *Server) usageCSVRows(labels []string, snaps []usage.Snapshot, now time.Time) []usageCSVRow {
	quotaPeriod, limit := s.quotaWindow()
	quotaLabel := labelOf(quotaPeriod, now)

	rows := make([]usageCSVRow, 0, len(labels))
	for i, label := range labels {
		var snap usage.Snapshot
		if i < len(snaps) {
			snap = snaps[i]
		}
		row := usageCSVRow{
			period:      periodDisplay(label),
			keyID:       "",
			requests:    snap.Requests,
			searches:    snap.Searches,
			extracts:    snap.Extracts,
			maps:        snap.Maps,
			crawls:      snap.Crawls,
			research:    snap.Research,
			credits:     snap.Credits,
			tokensIn:    snap.TokensIn,
			tokensOut:   snap.TokensOut,
			quotaPeriod: quotaPeriod,
			// "0" is a real answer here: no quota is configured. The summary row
			// leaves it empty instead, because a sum over months has no single cap.
			creditLimit: strconv.FormatInt(limit, 10),
		}
		if start, end, ok := usage.PeriodBounds(label, now); ok {
			row.periodStart = start.Format(time.RFC3339)
			row.periodEnd = end.Format(time.RFC3339)
		}
		if snap.LastUsed > 0 {
			row.lastUsed = time.Unix(snap.LastUsed, 0).UTC().Format(time.RFC3339)
		}
		if limit > 0 && label == quotaLabel {
			remaining := limit - snap.Credits
			if remaining < 0 {
				remaining = 0
			}
			row.creditsRemaining = strconv.FormatInt(remaining, 10)
		}
		rows = append(rows, row)
	}
	return rows
}

// usageTotalRow sums a set of rows.
//
// Only the counters are summed, plus last_used as the newest activity inside the
// range ("when was this customer last seen"). Window fields and the quota fields are
// deliberately absent: a sum over months is not a window, and a "remaining" figure
// for a range would be a number nobody can act on.
func usageTotalRow(rows []usageCSVRow) usageCSVRow {
	total := usageCSVRow{period: usageTotalLabel}
	for _, row := range rows {
		total.requests += row.requests
		total.searches += row.searches
		total.extracts += row.extracts
		total.maps += row.maps
		total.crawls += row.crawls
		total.research += row.research
		total.credits += row.credits
		total.tokensIn += row.tokensIn
		total.tokensOut += row.tokensOut
		if row.lastUsed > total.lastUsed {
			total.lastUsed = row.lastUsed
		}
	}
	return total
}

// parseUsageRange turns from/to into the list of month labels to export, oldest
// first. Both bounds are inclusive and must be YYYY-MM; the current month is the
// newest label allowed, because invoicing a future month is a client bug.
func parseUsageRange(from, to string, now time.Time) ([]string, error) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" {
		return nil, fmt.Errorf("from and to are both required, as YYYY-MM")
	}
	start, err := time.Parse("2006-01", from)
	if err != nil {
		return nil, fmt.Errorf("from must be YYYY-MM")
	}
	end, err := time.Parse("2006-01", to)
	if err != nil {
		return nil, fmt.Errorf("to must be YYYY-MM")
	}
	if end.Before(start) {
		return nil, fmt.Errorf("to must not be earlier than from")
	}
	thisMonth, _ := time.Parse("2006-01", now.UTC().Format("2006-01"))
	if end.After(thisMonth) {
		return nil, fmt.Errorf("to must not be in the future")
	}

	labels := make([]string, 0, maxUsageRangeMonths)
	for cur := start; !cur.After(end); cur = cur.AddDate(0, 1, 0) {
		labels = append(labels, cur.Format("2006-01"))
		if len(labels) > maxUsageRangeMonths {
			return nil, fmt.Errorf("a range may cover at most %d months", maxUsageRangeMonths)
		}
	}
	return labels, nil
}

// serveUsageCSV resolves the requested windows, reads one snapshot per window and
// writes the file.
func (s *Server) serveUsageCSV(w http.ResponseWriter, r *http.Request, now time.Time) {
	q := r.URL.Query()
	from, to := q.Get("from"), q.Get("to")
	period := q.Get("period")

	var (
		labels []string
		err    error
	)
	switch {
	case from != "" || to != "":
		if strings.TrimSpace(period) != "" {
			writeError(w, r, Errorf(http.StatusBadRequest, "use either period or from/to, not both"))
			return
		}
		labels, err = parseUsageRange(from, to, now)
		if err != nil {
			writeError(w, r, Errorf(http.StatusBadRequest, "%s", err.Error()))
			return
		}
	default:
		label, lerr := usage.PeriodLabel(period, now)
		if lerr != nil {
			writeError(w, r, Errorf(http.StatusBadRequest, "%s", lerr.Error()))
			return
		}
		labels = []string{label}
	}

	if s.usage == nil {
		// Without a store every counter is zero, and a zeroed invoice is worse than
		// an error: it looks like "nothing to pay".
		writeError(w, r, Errorf(http.StatusServiceUnavailable, "usage storage unavailable"))
		return
	}

	key := APIKeyFromContext(r.Context())
	snaps := make([]usage.Snapshot, 0, len(labels))
	for _, label := range labels {
		snap, serr := s.usage.SnapshotPeriod(r.Context(), key, label)
		if serr != nil {
			writeError(w, r, Errorf(http.StatusServiceUnavailable, "usage storage unavailable"))
			return
		}
		snaps = append(snaps, snap)
	}

	rows := s.usageCSVRows(labels, snaps, now)
	// One period needs no summary line; a range does, and so does anything an
	// invoice is generated from.
	if len(rows) > 1 {
		rows = append(rows, usageTotalRow(rows))
	}
	for i := range rows {
		rows[i].keyID = usageKeyID(r)
	}

	setUsageCSVHeaders(w, labels)
	if err := writeUsageCSV(w, rows); err != nil {
		// The status line is already on the wire, so there is nothing to change; log
		// it so a truncated download is explainable instead of mysterious.
		observability.FromContext(r.Context()).Warn("usage csv export failed",
			"error", err, "request_id", RequestID(r.Context()))
	}
}

// setUsageCSVHeaders makes the response a download rather than something a browser
// renders, and names the file after the exported window.
func setUsageCSVHeaders(w http.ResponseWriter, labels []string) {
	span := "all"
	if len(labels) > 0 && labels[0] != usage.PeriodAll {
		span = labels[0]
		if len(labels) > 1 {
			span += "_" + labels[len(labels)-1]
		}
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.csv"`, usageCSVFilenamePrefix, span))
	// A CSV is a file, not a page: never let a browser sniff it into HTML.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
}

// writeUsageCSV streams the header row and every data row.
//
// csv.Writer quotes only when it has to, which keeps the file readable in a diff
// and in the spreadsheet most people will open it in.
func writeUsageCSV(w http.ResponseWriter, rows []usageCSVRow) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(usageCSVHeader); err != nil {
		return err
	}
	for _, row := range rows {
		if err := cw.Write(row.fields()); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}
