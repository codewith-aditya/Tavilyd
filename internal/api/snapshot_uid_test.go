package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Snapshot UID tests: capture mints a UID, a replay names the newest capture, the
// metadata endpoint is authenticated and tenant-scoped, and a date-only capture from
// before this feature keeps replaying unchanged.

// get is the read side of testEnv.post: the metadata endpoint is a GET.
func (e *testEnv) get(t *testing.T, path, key string) httpResult {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return httpResult{status: resp.StatusCode, body: body, header: resp.Header, elapsed: time.Since(start)}
}

// capturedUID asserts one search response carries the same well-formed UID in the
// body and in X-Snapshot-UID, and returns it.
func capturedUID(t *testing.T, res httpResult) string {
	t.Helper()
	if res.status != http.StatusOK {
		t.Fatalf("capture status = %d (%s)", res.status, res.body)
	}
	var out SearchResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if out.SnapshotUID == "" {
		t.Fatalf("no snapshot_uid in the response: %s", res.body)
	}
	if !validSnapshotUID(out.SnapshotUID) {
		t.Fatalf("snapshot_uid %q is not a minted UID", out.SnapshotUID)
	}
	if got := res.header.Get("X-Snapshot-UID"); got != out.SnapshotUID {
		t.Fatalf("X-Snapshot-UID = %q, body snapshot_uid = %q", got, out.SnapshotUID)
	}
	return out.SnapshotUID
}

// snapshotMetadata reads GET /snapshots/{uid} and fails unless it is a 200.
func (e *testEnv) snapshotMetadata(t *testing.T, uid, key string) SnapshotMetadata {
	t.Helper()
	res := e.get(t, "/snapshots/"+uid, key)
	if res.status != http.StatusOK {
		t.Fatalf("GET /snapshots/%s status = %d (%s)", uid, res.status, res.body)
	}
	var meta SnapshotMetadata
	if err := json.Unmarshal(res.body, &meta); err != nil {
		t.Fatalf("metadata body: %v (%s)", err, res.body)
	}
	return meta
}

func TestSearchSnapshotCaptureMintsUIDAndMetadata(t *testing.T) {
	env := newTestEnv(t, nil)
	live := env.post(t, "/search", map[string]any{"query": "go pipelines", "max_results": 10}, testKey)
	uid := capturedUID(t, live)

	meta := env.snapshotMetadata(t, uid, testKey)
	if meta.SnapshotUID != uid {
		t.Fatalf("metadata uid = %q, want %q", meta.SnapshotUID, uid)
	}
	if meta.SnapshotID != today() {
		t.Fatalf("metadata date = %q, want %q", meta.SnapshotID, today())
	}
	if meta.Query != "go pipelines" {
		t.Fatalf("metadata query = %q", meta.Query)
	}
	if !strings.HasPrefix(meta.ParamsHash, "srch:") {
		t.Fatalf("params_hash = %q, want an srch: fingerprint", meta.ParamsHash)
	}
	if want := snapshotPayloadKey(today(), meta.ParamsHash); meta.CacheKey != want {
		t.Fatalf("cache_key = %q, want %q", meta.CacheKey, want)
	}
	if meta.CapturedAt.IsZero() || meta.ExpiresAt.IsZero() {
		t.Fatalf("timestamps missing: %+v", meta)
	}
	if d := meta.ExpiresAt.Sub(meta.CapturedAt); d != env.srv.cfg.SnapshotTTL {
		t.Fatalf("expires_at - captured_at = %s, want SNAPSHOT_TTL %s", d, env.srv.cfg.SnapshotTTL)
	}
	// The metadata names the entry a replay actually reads, so the audit trail points
	// at the bytes it claims to describe.
	stored, ok := env.cache.Get(context.Background(), meta.CacheKey)
	if !ok || len(stored) == 0 {
		t.Fatalf("cache_key %q does not resolve to a payload", meta.CacheKey)
	}
	// Metadata is provenance: the capturing key is store-only, results never appear.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(env.get(t, "/snapshots/"+uid, testKey).body, &fields); err != nil {
		t.Fatalf("metadata fields: %v", err)
	}
	for _, hidden := range []string{"tenant", "results"} {
		if _, leaked := fields[hidden]; leaked {
			t.Fatalf("metadata endpoint exposed %q: %s", hidden, env.get(t, "/snapshots/"+uid, testKey).body)
		}
	}
}

func TestSearchSnapshotTwoCapturesMintDistinctUIDs(t *testing.T) {
	// CACHE_TTL=1ms makes the second identical search a genuine capture instead of a
	// cache hit, which is what "two captures of the same query on the same day" means.
	env := newTestEnv(t, map[string]string{"CACHE_TTL": "1ms"})
	body := map[string]any{"query": "go pipelines", "max_results": 10}
	first := capturedUID(t, env.post(t, "/search", body, testKey))
	time.Sleep(10 * time.Millisecond)
	second := capturedUID(t, env.post(t, "/search", body, testKey))
	if first == second {
		t.Fatalf("both captures got uid %q; a UID must name one capture", first)
	}

	// Both records survive: the first capture stays auditable after the second
	// overwrote the payload under the same date key.
	if got := env.snapshotMetadata(t, first, testKey); got.SnapshotUID != first {
		t.Fatalf("first capture metadata = %+v", got)
	}
	if got := env.snapshotMetadata(t, second, testKey); got.SnapshotUID != second {
		t.Fatalf("second capture metadata = %+v", got)
	}

	// The replay must not need discovery, and it names the newest capture.
	env.searx.Close()
	replayBody := map[string]any{
		"query": "go pipelines", "search_depth": "snapshot", "snapshot_id": today(), "max_results": 10,
	}
	replay := env.post(t, "/search", replayBody, testKey)
	if replay.status != http.StatusOK {
		t.Fatalf("replay status = %d (%s)", replay.status, replay.body)
	}
	if got := replay.header.Get("X-Snapshot-UID"); got != second {
		t.Fatalf("replay X-Snapshot-UID = %q, want the newest capture %q", got, second)
	}
	var out SearchResponse
	if err := json.Unmarshal(replay.body, &out); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if out.SnapshotUID != second {
		t.Fatalf("replay snapshot_uid = %q, want %q", out.SnapshotUID, second)
	}

	// Deterministic: asking again answers the same UID.
	again := env.post(t, "/search", replayBody, testKey)
	if got := again.header.Get("X-Snapshot-UID"); got != second {
		t.Fatalf("second replay X-Snapshot-UID = %q, want %q", got, second)
	}
}

func TestSearchSnapshotCacheHitMintsNoUID(t *testing.T) {
	env := newTestEnv(t, nil)
	body := map[string]any{"query": "go pipelines", "max_results": 10}
	first := capturedUID(t, env.post(t, "/search", body, testKey))
	second := env.post(t, "/search", body, testKey)
	if second.status != http.StatusOK {
		t.Fatalf("status = %d (%s)", second.status, second.body)
	}
	if got := second.header.Get("X-Snapshot-UID"); got != "" {
		t.Fatalf("cache hit carried X-Snapshot-UID = %q", got)
	}
	if bytes.Contains(second.body, []byte("snapshot_uid")) {
		t.Fatalf("cache hit minted a snapshot_uid: %s", second.body)
	}
	// The capture the first request made is what remains for that date.
	replay := env.post(t, "/search", map[string]any{
		"query": "go pipelines", "search_depth": "snapshot", "snapshot_id": today(), "max_results": 10,
	}, testKey)
	if got := replay.header.Get("X-Snapshot-UID"); got != first {
		t.Fatalf("replay X-Snapshot-UID = %q, want %q", got, first)
	}
}

func TestSearchSnapshotNocacheMintsNoUID(t *testing.T) {
	env := newTestEnv(t, nil)
	res := env.post(t, "/search?nocache=1", map[string]any{"query": "nocache capture", "max_results": 10}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d (%s)", res.status, res.body)
	}
	if got := res.header.Get("X-Snapshot-UID"); got != "" {
		t.Fatalf("nocache carried X-Snapshot-UID = %q", got)
	}
	if bytes.Contains(res.body, []byte("snapshot_uid")) {
		t.Fatalf("nocache minted a snapshot_uid: %s", res.body)
	}
	// ?nocache=1 skips capture entirely: there is nothing to replay for that date.
	replay := env.post(t, "/search", map[string]any{
		"query": "nocache capture", "search_depth": "snapshot", "snapshot_id": today(), "max_results": 10,
	}, testKey)
	if replay.status != http.StatusNotFound {
		t.Fatalf("replay status = %d, want 404 (%s)", replay.status, replay.body)
	}
}

func TestSnapshotCaptureSkipsPartialAndEmptyPayloads(t *testing.T) {
	env := newTestEnv(t, nil)
	ten := 10
	v, err := (&SearchRequest{Query: "partial capture", MaxResults: &ten}).Validate()
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	payloadKey := snapshotPayloadKey(today(), snapshotParamsHash(v, env.srv.cfg.CacheVersion))
	raw := []byte(`{"query":"partial capture","partial":true,"results":[]}`)
	if uid := env.srv.captureSnapshot(context.Background(), v, raw, &searchPayload{Query: v.Query, Partial: true}); uid != "" {
		t.Fatalf("a partial payload minted uid %q", uid)
	}
	if _, ok := env.cache.Get(context.Background(), payloadKey); ok {
		t.Fatal("a partial payload was captured")
	}
	if uid := env.srv.captureSnapshot(context.Background(), v, nil, &searchPayload{Query: v.Query}); uid != "" {
		t.Fatalf("an empty payload minted uid %q", uid)
	}
	// The same payload without the partial flag is captured, so the checks above test
	// the guard rather than a broken setup.
	if uid := env.srv.captureSnapshot(context.Background(), v, raw, &searchPayload{Query: v.Query}); !validSnapshotUID(uid) {
		t.Fatalf("a complete payload minted no UID (%q)", uid)
	}
	if _, ok := env.cache.Get(context.Background(), payloadKey); !ok {
		t.Fatal("a complete payload was not captured")
	}
}

func TestSearchSnapshotReplayWithoutUIDIsBackwardCompatible(t *testing.T) {
	env := newTestEnv(t, nil)
	// A date-keyed capture from before UIDs existed: payload only, no metadata.
	const date = "20260102"
	ten := 10
	v, err := (&SearchRequest{Query: "legacy capture", MaxResults: &ten}).Validate()
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	raw, err := json.Marshal(searchPayload{
		Query:   "legacy capture",
		Results: []SearchResult{{Title: "Legacy", URL: env.htmlURL[0], Content: "captured before uids", Score: 0.9}},
	})
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	env.cache.Set(context.Background(), snapshotSearchKey(v, env.srv.cfg.CacheVersion, date), raw, time.Hour)

	res := env.post(t, "/search", map[string]any{
		"query": "legacy capture", "search_depth": "snapshot", "snapshot_id": date, "max_results": 10,
	}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("replay status = %d (%s)", res.status, res.body)
	}
	if got := res.header.Get("X-Snapshot"); got != date {
		t.Fatalf("X-Snapshot = %q, want %q", got, date)
	}
	if got := res.header.Get("X-Snapshot-UID"); got != "" {
		t.Fatalf("a date-only capture reported X-Snapshot-UID = %q", got)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(res.body, &fields); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if _, ok := fields["snapshot_uid"]; ok {
		t.Fatalf("a date-only capture reported snapshot_uid: %s", res.body)
	}
	var out SearchResponse
	if err := json.Unmarshal(res.body, &out); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if len(out.Results) != 1 || out.Results[0].URL != env.htmlURL[0] {
		t.Fatalf("replayed results = %+v, want the legacy payload", out.Results)
	}
}

func TestSnapshotMetadataEndpointAuthAnd404(t *testing.T) {
	env := newTestEnv(t, nil)
	uid := capturedUID(t, env.post(t, "/search", map[string]any{"query": "audit me", "max_results": 10}, testKey))

	for name, key := range map[string]string{"no credential": "", "wrong credential": "not-a-key"} {
		if res := env.get(t, "/snapshots/"+uid, key); res.status != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401 (%s)", name, res.status, res.body)
		}
	}
	unknown := "snap_20260102T101112_0011223344556677"
	if res := env.get(t, "/snapshots/"+unknown, testKey); res.status != http.StatusNotFound {
		t.Fatalf("unknown uid status = %d, want 404 (%s)", res.status, res.body)
	}
	// Anything that is not a minted UID is a 404 and never reaches the cache: a date,
	// a prefix, junk characters, a truncated or over-long digest, an internal key.
	for _, bad := range []string{today(), "snap_", "snap_20260102T101112", "snap_20260102T101112_0011",
		"snap_20260102T101112_00112233445566zz", "snap_20260102T101112_0011223344556677ff",
		"snapidx:20260102:srch:00"} {
		if res := env.get(t, "/snapshots/"+bad, testKey); res.status != http.StatusNotFound {
			t.Fatalf("%q: status = %d, want 404 (%s)", bad, res.status, res.body)
		}
	}
}

func TestSnapshotMetadataEndpointHidesOtherTenants(t *testing.T) {
	const otherKey = "second-tenant-key"
	env := newTestEnv(t, map[string]string{"API_KEY": testKey + "," + otherKey})
	uid := capturedUID(t, env.post(t, "/search", map[string]any{"query": "tenant audit", "max_results": 10}, testKey))

	if got := env.snapshotMetadata(t, uid, testKey); got.SnapshotUID != uid {
		t.Fatalf("owner metadata = %+v", got)
	}
	// Another tenant probing the id gets the same 404 as for an unknown one, so it
	// cannot confirm the capture exists.
	if res := env.get(t, "/snapshots/"+uid, otherKey); res.status != http.StatusNotFound {
		t.Fatalf("foreign read status = %d, want 404 (%s)", res.status, res.body)
	}
	// The payload itself is shared across keys, exactly as it was before UIDs: a
	// replay by another key serves it and names the capture it served. The audit
	// record stays with the key that made it.
	replay := env.post(t, "/search", map[string]any{
		"query": "tenant audit", "search_depth": "snapshot", "snapshot_id": today(), "max_results": 10,
	}, otherKey)
	if replay.status != http.StatusOK {
		t.Fatalf("foreign replay status = %d (%s)", replay.status, replay.body)
	}
	if got := replay.header.Get("X-Snapshot-UID"); got != uid {
		t.Fatalf("foreign replay X-Snapshot-UID = %q, want %q", got, uid)
	}
	if res := env.get(t, "/snapshots/"+uid, otherKey); res.status != http.StatusNotFound {
		t.Fatalf("foreign read after a replay status = %d, want 404", res.status)
	}
}

func TestSnapshotMetadataExpiresWithSnapshotTTL(t *testing.T) {
	env := newTestEnv(t, map[string]string{"SNAPSHOT_TTL": "150ms"})
	uid := capturedUID(t, env.post(t, "/search", map[string]any{"query": "expiring audit", "max_results": 10}, testKey))
	env.snapshotMetadata(t, uid, testKey)

	time.Sleep(400 * time.Millisecond) // past SNAPSHOT_TTL, so the record has expired
	if res := env.get(t, "/snapshots/"+uid, testKey); res.status != http.StatusNotFound {
		t.Fatalf("expired uid status = %d, want 404 (%s)", res.status, res.body)
	}
	// The payload expires with its metadata: nothing can point at bytes that are gone.
	replay := env.post(t, "/search", map[string]any{
		"query": "expiring audit", "search_depth": "snapshot", "snapshot_id": today(), "max_results": 10,
	}, testKey)
	if replay.status != http.StatusNotFound {
		t.Fatalf("replay status = %d, want 404 (%s)", replay.status, replay.body)
	}
}

func TestSnapshotUIDFormat(t *testing.T) {
	at := time.Date(2026, 12, 29, 10, 4, 12, 0, time.UTC)
	uid, err := newSnapshotUID(at, bytes.NewReader(bytes.Repeat([]byte{0xab}, 16)))
	if err != nil {
		t.Fatalf("newSnapshotUID: %v", err)
	}
	if want := "snap_20261229T100412_abababababababab"; uid != want {
		t.Fatalf("uid = %q, want %q", uid, want)
	}
	if !validSnapshotUID(uid) {
		t.Fatalf("%q was rejected by its own validator", uid)
	}
	if _, err := newSnapshotUID(at, strings.NewReader("short")); err == nil {
		t.Fatal("a failing entropy source must be an error, not a guessable UID")
	}
	for _, bad := range []string{"", "snap_20261229T100412", "snap_20261229T100412_ab",
		"snap_20261229T100412_ABABABABABABABAB", "20261229", "snap:20261229:srch:00",
		" snap_20261229T100412_abababababababab"} {
		if validSnapshotUID(bad) {
			t.Fatalf("%q was accepted as a UID", bad)
		}
	}
}

// mapCache is a snapshotCache for the store tests: concurrent-safe, TTL-aware enough
// to be honest about a disabled write.
type mapCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMapCache() *mapCache { return &mapCache{data: map[string][]byte{}} }

func (c *mapCache) Get(_ context.Context, key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.data[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

func (c *mapCache) Set(_ context.Context, key string, value []byte, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = append([]byte(nil), value...)
}

func TestSnapshotStoreLatestIsDeterministic(t *testing.T) {
	ctx := context.Background()
	st := newSnapshotStore(newMapCache(), time.Hour)
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	stamp := base
	st.now = func() time.Time { return stamp }
	st.rand = bytes.NewReader(bytes.Repeat([]byte{0x01}, 8*snapshotUIDAttempts))

	const params = "srch:0000000000000000000000000000000000000000000000000000000000000000"
	rec := snapshotRecord{SnapshotID: "20261229", Query: "q", ParamsHash: params, CacheKey: "snap:20261229:" + params}
	first, err := st.Capture(ctx, rec)
	if err != nil {
		t.Fatalf("capture 1: %v", err)
	}
	stamp = base.Add(time.Second)
	second, err := st.Capture(ctx, rec)
	if err != nil {
		t.Fatalf("capture 2: %v", err)
	}
	if first == second {
		t.Fatal("two captures shared one UID")
	}
	if got, ok := st.Latest(ctx, "20261229", params); !ok || got != second {
		t.Fatalf("Latest = %q (ok=%v), want the newer capture %q", got, ok, second)
	}
	// Same instant: the UID is the tie-break, so the answer is one value and not
	// "whichever the index happened to list last".
	stamp = base
	st.rand = bytes.NewReader(append(bytes.Repeat([]byte{0x02}, 8), bytes.Repeat([]byte{0x03}, 8)...))
	third, err := st.Capture(ctx, rec)
	if err != nil {
		t.Fatalf("capture 3: %v", err)
	}
	want := second
	if third > second {
		want = third
	}
	for i := 0; i < 5; i++ {
		if got, ok := st.Latest(ctx, "20261229", params); !ok || got != want {
			t.Fatalf("Latest = %q (ok=%v), want %q on read %d", got, ok, want, i)
		}
	}
	// A different parameter set or day is a different capture, never the one above.
	if _, ok := st.Latest(ctx, "20261229", "srch:other"); ok {
		t.Fatal("Latest answered for a parameter set with no captures")
	}
	if _, ok := st.Latest(ctx, "20261230", params); ok {
		t.Fatal("Latest answered for a day with no captures")
	}
}

func TestSnapshotStoreConcurrentCapturesAreAllRecorded(t *testing.T) {
	ctx := context.Background()
	st := newSnapshotStore(newMapCache(), time.Hour)
	const (
		n      = 12
		params = "srch:1111111111111111111111111111111111111111111111111111111111111111"
	)
	uids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid, err := st.Capture(ctx, snapshotRecord{SnapshotID: "20261229", Query: "q", ParamsHash: params})
			if err != nil {
				errs[i] = err
				return
			}
			uids[i] = uid
		}(i)
	}
	wg.Wait()

	seen := make(map[string]struct{}, n)
	for i, uid := range uids {
		if errs[i] != nil {
			t.Fatalf("capture %d: %v", i, errs[i])
		}
		if _, dup := seen[uid]; dup {
			t.Fatalf("uid %q was minted twice", uid)
		}
		seen[uid] = struct{}{}
		if _, ok := st.Lookup(ctx, uid); !ok {
			t.Fatalf("capture %d (%s) has no record", i, uid)
		}
	}
	// Every capture survived the index read-modify-write, and the newest is reachable
	// rather than merely the last writer's.
	entries, ok := st.readIndex(ctx, snapshotIndexKey("20261229", params))
	if !ok || len(entries) != n {
		t.Fatalf("index holds %d entries, want %d", len(entries), n)
	}
	if got, ok := st.Latest(ctx, "20261229", params); !ok {
		t.Fatal("Latest found no capture after concurrent writes")
	} else if _, known := seen[got]; !known {
		t.Fatalf("Latest = %q, which is not one of the captures", got)
	}
	for _, entry := range entries {
		if _, ok := st.Lookup(ctx, entry.SnapshotUID); !ok {
			t.Fatalf("index points at %q, which has no record", entry.SnapshotUID)
		}
	}
}

func TestSnapshotStoreDisabledAnswersNothing(t *testing.T) {
	ctx := context.Background()
	st := newSnapshotStore(newMapCache(), 0)
	if _, err := st.Capture(ctx, snapshotRecord{SnapshotID: today(), Query: "q"}); !errors.Is(err, errSnapshotStoreDisabled) {
		t.Fatalf("Capture error = %v, want errSnapshotStoreDisabled", err)
	}
	if _, ok := st.Lookup(ctx, "snap_20261229T100412_abababababababab"); ok {
		t.Fatal("a disabled store answered a lookup")
	}
	if _, ok := st.Latest(ctx, today(), "srch:00"); ok {
		t.Fatal("a disabled store answered a replay")
	}
	var nilStore *snapshotStore
	if _, ok := nilStore.Lookup(ctx, "snap_20261229T100412_abababababababab"); ok {
		t.Fatal("a nil store answered a lookup")
	}
	if _, ok := nilStore.Latest(ctx, today(), "srch:00"); ok {
		t.Fatal("a nil store answered a replay")
	}
}
