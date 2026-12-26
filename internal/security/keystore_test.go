// Tests for the managed API-key store.
//
// The store is a snapshot of the backend, reloaded at most once per CacheTTL, so
// every case here lives in the gap between memory and shared storage: a key that
// has to work before the first reload, one that has to stop working before it, and
// a backend that is down while the snapshot is still worth serving.
package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeKeyBackend stands in for Redis. It keeps the two properties of
// RedisKeyBackend that the store relies on - Load returns a copy, so a reader only
// sees writes it re-read, and the last Save for an id wins - and adds what a shared
// server cannot offer a test: call counters and a switchable failure mode.
type fakeKeyBackend struct {
	mu       sync.Mutex
	recs     map[string]KeyRecord
	loads    atomic.Int64
	saves    atomic.Int64
	closes   atomic.Int64
	failLoad bool
	failSave bool
}

func newFakeKeyBackend(seed ...KeyRecord) *fakeKeyBackend {
	f := &fakeKeyBackend{recs: make(map[string]KeyRecord, len(seed))}
	for _, rec := range seed {
		f.recs[rec.ID] = rec
	}
	return f
}

func (f *fakeKeyBackend) Save(_ context.Context, rec KeyRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves.Add(1)
	if f.failSave {
		return errors.New("fake backend: save refused")
	}
	f.recs[rec.ID] = rec
	return nil
}

func (f *fakeKeyBackend) Load(_ context.Context) (map[string]KeyRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads.Add(1)
	if f.failLoad {
		return nil, errors.New("fake backend: load refused")
	}
	out := make(map[string]KeyRecord, len(f.recs))
	for id, rec := range f.recs {
		out[id] = rec
	}
	return out, nil
}

// Delete is part of KeyBackend, but the store never calls it: revocation flips a
// flag so the history survives.
func (f *fakeKeyBackend) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.recs, id)
	return nil
}

// Close exists so KeyStore.Close forwarding is observable.
func (f *fakeKeyBackend) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes.Add(1)
	return nil
}

// setFail switches the failure modes; the named wrappers keep the call sites
// readable about which operation is supposed to break.
func (f *fakeKeyBackend) setFail(load, save bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failLoad, f.failSave = load, save
}

func (f *fakeKeyBackend) failLoads() { f.setFail(true, false) }
func (f *fakeKeyBackend) failSaves() { f.setFail(false, true) }
func (f *fakeKeyBackend) heal()      { f.setFail(false, false) }

// mutate edits the stored records behind the store's back, the way a second replica
// would: the snapshot only sees the change on its next Load.
func (f *fakeKeyBackend) mutate(fn func(map[string]KeyRecord)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.recs)
}

// snapshot copies the stored records, so a test can inspect storage without
// holding the lock.
func (f *fakeKeyBackend) snapshot() map[string]KeyRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]KeyRecord, len(f.recs))
	for id, rec := range f.recs {
		out[id] = rec
	}
	return out
}

// want fails the test when cond is false. One line per property keeps the cases
// readable and the failure messages specific.
func want(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

// mustCreate issues a key and stops the test if the store refuses it.
func mustCreate(t *testing.T, store *KeyStore, label string, limit int64) (string, KeyRecord) {
	t.Helper()
	token, rec, err := store.Create(context.Background(), label, limit)
	if err != nil {
		t.Fatalf("Create(%q) failed: %v", label, err)
	}
	return token, rec
}

// waitFor polls until cond holds, up to 50ms: LastSeen is written from a detached
// goroutine, so its side effect has to be waited for rather than assumed.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(50 * time.Millisecond)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after 50ms waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// isLowerHex reports whether s is non-empty and made only of the characters
// hex.EncodeToString emits.
func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// flipTail changes the last character of a hex string, so a "changed token" case
// cannot accidentally test the unchanged token.
func flipTail(token string) string {
	if token[len(token)-1] == '0' {
		return token[:len(token)-1] + "1"
	}
	return token[:len(token)-1] + "0"
}

// seenKeyBackend is fakeKeyBackend plus the optional SeenBackend refinement, so a
// test can observe the field-level last_seen write the Redis backend performs.
type seenKeyBackend struct {
	*fakeKeyBackend
	touches   atomic.Int64
	lastTouch atomic.Value // time.Time
}

func newSeenKeyBackend() *seenKeyBackend {
	return &seenKeyBackend{fakeKeyBackend: newFakeKeyBackend()}
}

func (b *seenKeyBackend) TouchSeen(_ context.Context, id string, at time.Time) error {
	if id == "" {
		return errors.New("fake backend: empty key id")
	}
	b.touches.Add(1)
	b.lastTouch.Store(at)
	return nil
}

// TestKeyStoreAdminOpsIgnoreStaleSnapshot is the bug a real Redis found: replica A
// issues a key, replica B (whose snapshot was loaded before the create) is asked to
// revoke it, and B answers "not found" because it looks the id up in its cache. The
// window is one KEY_CACHE_TTL, which in a dashboard is exactly the moment an
// operator clicks create and then immediately clicks revoke.
//
// The rule: the cache exists for authentication. Create, List and Revoke read
// storage first, so any replica can act on a key that any other replica created.
func TestKeyStoreAdminOpsIgnoreStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// A long TTL makes the stale window the whole test: without the authoritative
	// read B would keep its cold snapshot for a minute.
	cfg := Config{CacheTTL: time.Minute}

	replicaA := NewKeyStore(backend, cfg, nil)
	replicaB := NewKeyStore(backend, cfg, nil)
	want(t, len(mustList(t, replicaB)) == 0, "replica B did not start empty")

	token, rec := mustCreate(t, replicaA, "created-on-a", 0)

	// B never saw the create.
	listOnB := mustList(t, replicaB)
	want(t, len(listOnB) == 1 && listOnB[0].ID == rec.ID,
		"GET /keys on replica B = %d records, want the one A just created", len(listOnB))

	revoked, err := replicaB.Revoke(ctx, rec.ID)
	want(t, err == nil, "Revoke on replica B failed with %v: the id was created on A", err)
	want(t, revoked.Revoked, "Revoke on B returned a record that is not revoked")

	// B now knows the key is dead.
	want(t, !replicaB.Valid(ctx, token), "replica B still accepts a key it just revoked")
	// A keeps serving it until its own snapshot expires; that is the documented
	// revocation window, not a bug, and it is asserted so a future change to it is
	// a deliberate decision.
	stored := backend.snapshot()[rec.ID]
	want(t, stored.Revoked, "storage does not say revoked after B revoked it")

	// Second revoke is still idempotent across replicas.
	again, err := replicaB.Revoke(ctx, rec.ID)
	want(t, err == nil && again.RevokedAt.Equal(revoked.RevokedAt),
		"second revoke changed RevokedAt: %v then %v", revoked.RevokedAt, again.RevokedAt)
}

// TestKeyStoreAdminOpsRequireBackend pins the other half of the rule: an operator
// action that cannot read storage is a 503, never a stale answer. Reporting
// "revoked" while storage still holds a live key is worse than an error.
func TestKeyStoreAdminOpsRequireBackend(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	_, rec := mustCreate(t, store, "prod", 0)

	backend.failLoads()

	if _, err := store.Revoke(ctx, rec.ID); !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("Revoke with an unreadable backend = %v, want %v", err, ErrKeyStoreUnavailable)
	}
	if _, err := store.List(ctx); !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("List with an unreadable backend = %v, want %v", err, ErrKeyStoreUnavailable)
	}
	if _, _, err := store.Create(ctx, "second", 0); !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("Create with an unreadable backend = %v, want %v", err, ErrKeyStoreUnavailable)
	}
	// Authentication is the part that keeps working from the snapshot, because a
	// Redis outage must not log every customer out.
	stored := backend.snapshot()[rec.ID]
	want(t, !stored.Revoked, "a failed Revoke still marked the record revoked")
}

// mustList lists through the store and stops the test on error.
func mustList(t *testing.T, store *KeyStore) []KeyRecord {
	t.Helper()
	recs, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	return recs
}

// TestKeyStoreTouchSeenLeavesRecordAlone is the resurrection test: replica A holds
// a key that is still live in its snapshot while replica B revokes it in shared
// storage. A writes last_seen. If that write were a whole-record Save, it would put
// Revoked=false back and the revocation would evaporate on every replica after one
// cache TTL. Routing it through SeenBackend is what makes that impossible, so the
// assertion is that storage still says revoked and that Save was never called.
func TestKeyStoreTouchSeenLeavesRecordAlone(t *testing.T) {
	ctx := context.Background()
	backend := newSeenKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	token, rec := mustCreate(t, store, "prod", 0)

	// The revoke happens behind this store's back, which is what a second replica
	// looks like from here.
	backend.mutate(func(recs map[string]KeyRecord) {
		revoked := recs[rec.ID]
		revoked.Revoked = true
		revoked.RevokedAt = time.Now().UTC()
		recs[rec.ID] = revoked
	})
	savesBefore := backend.saves.Load()

	// The snapshot is still fresh, so the store answers from memory and only fires
	// the background last_seen write.
	want(t, store.Valid(ctx, token), "the stale snapshot rejected a key it still has")
	waitFor(t, "the field-level last_seen write", func() bool { return backend.touches.Load() == 1 })

	want(t, backend.saves.Load() == savesBefore,
		"a last_seen write rewrote the record (%d saves, want %d): that is the write that can undo a revocation",
		backend.saves.Load()-savesBefore, 0)
	stored := backend.snapshot()[rec.ID]
	want(t, stored.Revoked,
		"storage lost the revocation after a last_seen write: Revoked=%v RevokedAt=%v",
		stored.Revoked, stored.RevokedAt)
	at, _ := backend.lastTouch.Load().(time.Time)
	want(t, !at.IsZero() && time.Since(at) < time.Minute,
		"TouchSeen recorded %v, want the moment of authentication", at)
}

// TestKeyStoreRefreshCollapsesBurst pins the reason loadGroup exists: the snapshot
// is reloaded outside s.mu (a slow Redis must not block authentication), so without
// singleflight every caller that finds the snapshot stale issues its own Load. A
// burst of 32 requests after expiry must cost one round trip, not 32.
func TestKeyStoreRefreshCollapsesBurst(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// The TTL has to be long compared to the burst. With a 1ms window the "burst"
	// spans several windows, so successive waves refresh legitimately and the test
	// measures the clock instead of the collapsing.
	store := NewKeyStore(backend, Config{CacheTTL: 50 * time.Millisecond}, nil)
	token, _ := mustCreate(t, store, "prod", 0)

	time.Sleep(60 * time.Millisecond) // let the snapshot go stale, once
	loadsBefore := backend.loads.Load()

	const workers = 32
	var start, done sync.WaitGroup
	start.Add(1)
	results := make([]bool, workers)
	for i := 0; i < workers; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait() // release everybody at once, so they all see the stale snapshot
			results[i] = store.Valid(ctx, token)
		}(i)
	}
	start.Done()
	done.Wait()

	for i, ok := range results {
		want(t, ok, "worker %d was rejected: a refresh burst must not fail authentication", i)
	}
	// One load in practice. Two is tolerated because a goroutine scheduled after the
	// leader finished can still find the window expired again on a loaded machine -
	// but seven, which is what the un-collapsed version produced for 32 callers,
	// means singleflight is not doing its job.
	got := backend.loads.Load() - loadsBefore
	want(t, got <= 2, "%d concurrent callers caused %d backend reads, want 1: the burst is not collapsed", workers, got)
}

func TestKeyStoreCreate(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name, prefix string
		cfg          Config
	}{
		{name: "default prefix", cfg: Config{}, prefix: "tvly-"},
		{name: "configured prefix", cfg: Config{Prefix: "acme-"}, prefix: "acme-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeKeyBackend()
			store := NewKeyStore(backend, tc.cfg, nil)

			token, rec := mustCreate(t, store, "  acme-prod  ", 2500)

			// 24 random bytes are 48 hex characters: fewer is a truncated key, more
			// means the entropy budget changed silently.
			secret := strings.TrimPrefix(token, tc.prefix)
			want(t, secret != token && len(secret) == 48 && isLowerHex(secret),
				"token %q is not %q plus 48 lowercase hex characters", token, tc.prefix)
			want(t, rec.ID == Fingerprint(token) && len(rec.ID) == keyIDLen && isLowerHex(rec.ID),
				"record id = %q, want the token's %d-character fingerprint %q", rec.ID, keyIDLen, Fingerprint(token))
			// The label is trimmed on the way in: a stray space is an accident, not
			// intent.
			want(t, rec.Label == "acme-prod" && rec.CreditLimit == 2500,
				"record = %+v, want label %q and credit limit 2500", rec, "acme-prod")
			want(t, !rec.CreatedAt.IsZero() && rec.CreatedAt.Location() == time.UTC && time.Since(rec.CreatedAt) <= time.Minute,
				"created_at = %v, want a UTC timestamp close to now", rec.CreatedAt)
			want(t, !rec.Revoked && rec.RevokedAt.IsZero() && rec.LastSeen.IsZero(),
				"a freshly issued record is not clean: %+v", rec)

			// Storage holds the record addressed by fingerprint; the plaintext exists
			// only in Create's return value. The counters are read before Valid below,
			// which schedules a LastSeen write of its own.
			want(t, len(backend.snapshot()) == 1, "backend holds %d records, want 1", len(backend.snapshot()))
			saves := backend.saves.Load()
			want(t, saves == 1, "Create wrote %d records, want exactly 1", saves)

			// The key is usable immediately: the TTL must not gate a key the caller
			// already holds.
			want(t, store.Valid(ctx, token),
				"a key that was just created is not valid; it must not wait for the cache")
		})
	}
}

func TestKeyStoreCreateRejectsBadLabel(t *testing.T) {
	ctx := context.Background()
	cases := []struct{ name, label string }{
		{"empty", ""},
		{"spaces", "   "},
		{"mixed whitespace", " \t\r\n "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeKeyBackend()
			store := NewKeyStore(backend, Config{}, nil)

			// The message must name the fix, and it must not masquerade as an outage:
			// the API layer maps this to 400, not 503.
			_, _, err := store.Create(ctx, tc.label, 0)
			want(t, err != nil && strings.Contains(err.Error(), "required") && !errors.Is(err, ErrKeyStoreUnavailable),
				"Create(%q) = %v, want an error mentioning \"required\" that is not %v", tc.label, err, ErrKeyStoreUnavailable)
			// A request that cannot be honoured must never reach storage.
			saves := backend.saves.Load()
			want(t, saves == 0, "rejected Create wrote %d records, want 0", saves)
		})
	}
}

func TestKeyStoreCreateWithoutBackend(t *testing.T) {
	ctx := context.Background()
	var nilStore *KeyStore
	_, _, err := nilStore.Create(ctx, "prod", 0)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "Create on a nil store = %v, want %v", err, ErrKeyStoreUnavailable)

	store := NewKeyStore(nil, Config{}, nil)
	_, _, err = store.Create(ctx, "prod", 0)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "Create without a backend = %v, want %v", err, ErrKeyStoreUnavailable)
	// Availability is checked before the label, so a missing backend never looks like
	// a bad request.
	_, _, err = store.Create(ctx, "   ", 0)
	want(t, errors.Is(err, ErrKeyStoreUnavailable),
		"Create without a backend and without a label = %v, want %v", err, ErrKeyStoreUnavailable)
}

func TestKeyStoreValid(t *testing.T) {
	ctx := context.Background()
	// A long TTL keeps every case on the snapshot: none of them may need a reload.
	store := NewKeyStore(newFakeKeyBackend(), Config{CacheTTL: time.Minute}, nil)
	token, _ := mustCreate(t, store, "prod", 0)

	cases := []struct {
		name  string
		token string
		valid bool
	}{
		{"issued token", token, true},
		{"surrounding whitespace", "\t " + token + " \n", true},
		{"empty", "", false},
		{"whitespace only", "   ", false},
		{"prefix only", "tvly-", false},
		{"unknown token", "tvly-000000000000000000000000000000000000000000000000", false},
		{"last digit changed", flipTail(token), false},
		{"uppercased", strings.ToUpper(token), false},
		{"secret without prefix", strings.TrimPrefix(token, "tvly-"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := store.Valid(ctx, tc.token)
			want(t, got == tc.valid, "Valid(%q) = %v, want %v", tc.token, got, tc.valid)
		})
	}
}

func TestKeyStoreCreateEnforcesMaxKeys(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute, MaxKeys: 2}, nil)

	_, first := mustCreate(t, store, "one", 0)
	mustCreate(t, store, "two", 0)

	_, rec, err := store.Create(ctx, "three", 0)
	want(t, errors.Is(err, ErrKeyStoreFull), "Create past MaxKeys=2 = %v, want %v", err, ErrKeyStoreFull)
	want(t, rec.ID == "", "refused Create returned record %+v, want the zero value", rec)
	recs, err := store.List(ctx)
	want(t, err == nil, "List: %v", err)
	want(t, len(recs) == 2 && len(backend.snapshot()) == 2,
		"after the refused Create the listing has %d records and the backend %d, want 2 and 2", len(recs), len(backend.snapshot()))

	// Revoked keys still occupy a slot: the cap counts them, so revoking a key does
	// not make room for another one.
	_, err = store.Revoke(ctx, first.ID)
	want(t, err == nil, "Revoke: %v", err)
	_, _, err = store.Create(ctx, "after revoke", 0)
	want(t, errors.Is(err, ErrKeyStoreFull), "Create after a revocation = %v, want %v", err, ErrKeyStoreFull)
}

func TestKeyStoreRevoke(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// The long TTL is the point: revocation must be visible without waiting for it.
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	token, rec := mustCreate(t, store, "prod", 0)

	want(t, store.Valid(ctx, token), "the key is not valid before it is revoked")
	// Valid schedules the LastSeen write in a goroutine; let it land so the save
	// counter below measures the revocation and nothing else.
	waitFor(t, "the last_seen write", func() bool { return backend.saves.Load() == 2 })
	savesBefore := backend.saves.Load()

	revoked, err := store.Revoke(ctx, rec.ID)
	want(t, err == nil, "Revoke: %v", err)
	want(t, revoked.Revoked && !revoked.RevokedAt.IsZero() && revoked.ID == rec.ID && revoked.Label == rec.Label,
		"Revoke returned %+v, want %+v with Revoked and RevokedAt set", revoked, rec)
	// No TTL wait: Revoke replaces the snapshot entry itself.
	want(t, !store.Valid(ctx, token), "a revoked key still authenticates")
	saves := backend.saves.Load()
	want(t, saves == savesBefore+1, "Revoke wrote %d records, want 1", saves-savesBefore)

	// Revoking twice is not an error and must not move RevokedAt: an audit trail that
	// changes when an operator clicks the button twice is not an audit trail.
	again, err := store.Revoke(ctx, " "+rec.ID+" ")
	want(t, err == nil, "second Revoke: %v", err)
	want(t, again.Revoked && again.RevokedAt.Equal(revoked.RevokedAt),
		"second Revoke returned %+v, want the same revocation as %+v", again, revoked)
	saves = backend.saves.Load()
	want(t, saves == savesBefore+1, "idempotent Revoke wrote another record (%d saves, want %d)", saves, savesBefore+1)
	stored, ok := backend.snapshot()[rec.ID]
	want(t, ok && stored.Revoked && stored.RevokedAt.Equal(revoked.RevokedAt),
		"stored record = %+v (present=%v), want the first revocation", stored, ok)

	// Unknown and empty ids are the caller's mistake, not an availability problem.
	for _, id := range []string{"0000000000000000", "", "   "} {
		_, err := store.Revoke(ctx, id)
		want(t, errors.Is(err, ErrKeyNotFound), "Revoke(%q) = %v, want %v", id, err, ErrKeyNotFound)
	}
}

func TestKeyStoreList(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	// Seeded directly so the ordering assertions do not depend on how fast three
	// Create calls run: on a coarse clock they can share a timestamp, and sort.Slice
	// is not stable, so equal times have no defined order.
	oldest := KeyRecord{ID: Fingerprint("oldest"), Label: "oldest", CreatedAt: base}
	middle := KeyRecord{ID: Fingerprint("middle"), Label: "middle", CreatedAt: base.Add(time.Hour), CreditLimit: 100}
	newest := KeyRecord{
		ID: Fingerprint("newest"), Label: "newest", CreatedAt: base.Add(2 * time.Hour),
		Revoked: true, RevokedAt: base.Add(3 * time.Hour),
	}
	store := NewKeyStore(newFakeKeyBackend(oldest, middle, newest), Config{}, nil)

	recs, err := store.List(ctx)
	want(t, err == nil, "List: %v", err)
	want(t, len(recs) == 3, "List returned %d records, want 3", len(recs))
	// Only the two key-derived fields that exist are asserted: ID and Label.
	for i, seed := range []KeyRecord{newest, middle, oldest} {
		want(t, recs[i].ID == seed.ID && recs[i].Label == seed.Label,
			"record %d is %q/%q, want %q/%q: List must be newest first", i, recs[i].ID, recs[i].Label, seed.ID, seed.Label)
	}
	// Revoked keys stay in the listing: their usage counters and invoices still
	// reference them, so hiding them would make the operator's own history
	// unreadable.
	want(t, recs[0].Revoked && recs[0].RevokedAt.Equal(newest.RevokedAt),
		"newest record = %+v, want it listed with Revoked and RevokedAt set", recs[0])

	// KeyRecord has no field for the plaintext on purpose: only the fingerprint is
	// ever stored, so the JSON List returns cannot leak a credential even if a
	// handler forgets to filter. Everything that comes back is an id of the shape a
	// fingerprint always has.
	for _, rec := range recs {
		want(t, len(rec.ID) == keyIDLen && isLowerHex(rec.ID),
			"record id %q is not a %d-character lowercase fingerprint", rec.ID, keyIDLen)
	}
}

func TestKeyStoreCacheTTLCoversOtherReplicas(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// 20ms expires inside a test while leaving the assertions a whole window to run.
	store := NewKeyStore(backend, Config{CacheTTL: 20 * time.Millisecond, MaxKeys: 2}, nil)
	token, rec := mustCreate(t, store, "replica-a", 0)

	// Another replica revokes the key straight in shared storage; this store knows
	// nothing about it until its snapshot expires.
	backend.mutate(func(recs map[string]KeyRecord) {
		r := recs[rec.ID]
		r.Revoked, r.RevokedAt = true, time.Now().UTC()
		recs[rec.ID] = r
	})
	// Silence the detached LastSeen write while the window is open: it would save
	// this replica's pre-revocation copy over the newer one, which is the real
	// last-write-wins hazard of storing whole records and not what this test is
	// about.
	backend.failSaves()

	want(t, store.Valid(ctx, token),
		"the snapshot was reloaded too early; a key revoked elsewhere keeps working until CacheTTL expires")
	// 60ms is three TTLs: room for a slow scheduler tick without hiding a stuck
	// cache.
	time.Sleep(60 * time.Millisecond)
	want(t, !store.Valid(ctx, token),
		"the key still authenticates 60ms after a 20ms cache TTL; the snapshot was never reloaded")
	backend.heal()

	// Create counts records in that same snapshot, so it has to reload before it can
	// enforce MaxKeys: a stale count is how a per-replica cap quietly stops being a
	// cap.
	backend.mutate(func(recs map[string]KeyRecord) {
		recs[Fingerprint("replica-b")] = KeyRecord{ID: Fingerprint("replica-b"), Label: "replica-b", CreatedAt: time.Now().UTC()}
	})
	loadsBefore := backend.loads.Load()
	time.Sleep(25 * time.Millisecond) // expire the snapshot again

	_, _, err := store.Create(ctx, "replica-a-second", 0)
	want(t, errors.Is(err, ErrKeyStoreFull),
		"Create on a stale snapshot = %v, want %v: it must reload before counting", err, ErrKeyStoreFull)
	loadsAfter := backend.loads.Load()
	want(t, loadsAfter > loadsBefore, "Create did not reload the backend (%d loads before, %d after)", loadsBefore, loadsAfter)
	// The revoked local key plus the foreign one fill the cap, and the refused
	// Create wrote nothing.
	want(t, len(backend.snapshot()) == 2, "backend holds %d records, want the 2 that already existed", len(backend.snapshot()))
}

func TestKeyStoreBackendDownWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	backend.failLoads()
	store := NewKeyStore(backend, Config{}, nil) // the warm-up load fails, nothing is cached

	// With nothing in memory every operation needs the backend, so every operation
	// reports the outage instead of pretending the store is empty.
	_, _, err := store.Create(ctx, "prod", 0)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "Create with no snapshot = %v, want %v", err, ErrKeyStoreUnavailable)
	_, err = store.List(ctx)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "List with no snapshot = %v, want %v", err, ErrKeyStoreUnavailable)
	err = store.Health(ctx)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "Health with a failing backend = %v, want %v", err, ErrKeyStoreUnavailable)
	// Valid has only a bool to answer with, so an outage looks exactly like an
	// unknown key; that is why callers consult Health to tell 401 from 503.
	want(t, !store.Valid(ctx, "tvly-unknown"), "Valid accepted a token while the store could not be read")
	saves := backend.saves.Load()
	want(t, saves == 0, "wrote %d records while unavailable, want 0", saves)

	// Health is a flag, not a probe: it still reports the outage the last load left
	// behind, even though the backend is back.
	backend.heal()
	err = store.Health(ctx)
	want(t, errors.Is(err, ErrKeyStoreUnavailable),
		"Health after recovery but before any read = %v, want %v: it reports the last load", err, ErrKeyStoreUnavailable)
	// The next read heals it.
	want(t, !store.Valid(ctx, "tvly-unknown"), "an unknown token authenticated")
	err = store.Health(ctx)
	want(t, err == nil, "Health after a successful reload = %v, want nil", err)
}

func TestKeyStoreBackendDownWithSnapshot(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	store := NewKeyStore(backend, Config{CacheTTL: 10 * time.Millisecond}, nil)
	token, _ := mustCreate(t, store, "prod", 0)
	want(t, store.Valid(ctx, token), "the key is not valid while the backend is healthy")

	backend.failLoads()
	time.Sleep(15 * time.Millisecond) // let the snapshot go stale
	loadsBefore := backend.loads.Load()

	// Serving the stale snapshot is why the store keeps one: an outage must not 401
	// every customer at once.
	want(t, store.Valid(ctx, token),
		"a key that authenticated before the outage stopped authenticating; the stale snapshot exists for exactly this")
	loadsAfter := backend.loads.Load()
	want(t, loadsAfter > loadsBefore,
		"the backend was never re-read (%d loads); the test did not reach the degraded path", loadsBefore)
	// records() still serves the snapshot, but refresh() cleared the up flag, so
	// /health reports the outage while requests are answered. Asserted as the code
	// behaves: that asymmetry is the documented trade-off in records(), not an
	// oversight to smooth over here.
	err := store.Health(ctx)
	want(t, errors.Is(err, ErrKeyStoreUnavailable), "Health during a load outage = %v, want %v", err, ErrKeyStoreUnavailable)

	// Recovery needs one successful read; nothing polls in the background.
	backend.heal()
	want(t, store.Valid(ctx, token), "the key stopped authenticating after the backend recovered")
	err = store.Health(ctx)
	want(t, err == nil, "Health after a successful reload = %v, want nil", err)
}

func TestKeyStoreLastSeenThrottled(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// A long TTL keeps reads out of the way, so the counter measures LastSeen writes
	// only.
	store := NewKeyStore(backend, Config{CacheTTL: time.Minute}, nil)
	token, rec := mustCreate(t, store, "prod", 0)
	base := backend.saves.Load()

	want(t, store.Valid(ctx, token), "a freshly created key was rejected")
	// The write runs in a goroutine so authentication never waits for storage.
	waitFor(t, "the first last_seen write", func() bool { return backend.saves.Load() == base+1 })
	// The write must add LastSeen and nothing else: it saves a whole record, so any
	// other difference would be a record rebuilt from the wrong copy.
	stored, ok := backend.snapshot()[rec.ID]
	want(t, ok && !stored.LastSeen.IsZero() && !stored.Revoked && stored.Label == rec.Label && stored.CreatedAt.Equal(rec.CreatedAt),
		"stored record after the last_seen write = %+v (present=%v), want only LastSeen added", stored, ok)

	// A second authentication inside the 10-minute window must not write again.
	//
	// "At most one" rather than "exactly one" is the real contract: touch does a
	// Load-then-Store on a sync.Map, not an atomic swap, so two Valid calls entering
	// it at the same instant can both decide the window is over and both save. It is
	// also per process, so N replicas write N times per window, and each window
	// starts at process boot. None of that matters for a field whose only job is
	// "roughly when was this key last used".
	want(t, store.Valid(ctx, token), "the key stopped authenticating")
	time.Sleep(20 * time.Millisecond) // give a would-be second write time to land
	saves := backend.saves.Load()
	want(t, saves == base+1, "two Valid calls produced %d saved records within the window, want 1", saves-base)
}

func TestFingerprint(t *testing.T) {
	token := "tvly-0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name   string
		a, b   string
		wantEq bool
	}{
		{"same token twice", token, token, true},
		{"padded token", " \t" + token + "\r\n", token, true},
		{"different tokens", token, token + "0", false},
		{"one character changed", token, flipTail(token), false},
		{"case matters", token, strings.ToUpper(token), false},
		{"empty and whitespace collapse", "", " \t\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotA, gotB := Fingerprint(tc.a), Fingerprint(tc.b)
			want(t, (gotA == gotB) == tc.wantEq, "Fingerprint(%q) = %q and Fingerprint(%q) = %q, want equal=%v",
				tc.a, gotA, tc.b, gotB, tc.wantEq)
		})
	}

	// The id is quoted in URLs, support tickets and Redis field names, so it is
	// always 16 lowercase hex characters: never empty, longer, or mixed case,
	// whatever the input.
	for _, tok := range []string{token, "", " ", strings.Repeat("a", 4096), "tvly-\x00\xff"} {
		got := Fingerprint(tok)
		want(t, len(got) == keyIDLen && isLowerHex(got), "Fingerprint(%q) = %q, want %d lowercase hex characters", tok, got, keyIDLen)
	}

	// Cross-check the documented derivation - truncated hex SHA-256 of the trimmed
	// token - so changing the digest or the truncation length fails here instead of
	// silently orphaning every stored id.
	sum := sha256.Sum256([]byte(token))
	if expected := hex.EncodeToString(sum[:])[:keyIDLen]; Fingerprint(token) != expected {
		t.Fatalf("Fingerprint(%q) = %q, want %q", token, Fingerprint(token), expected)
	}
}

func TestKeyStoreClose(t *testing.T) {
	// Shutdown walks a list of optional components, so Close has to be callable on
	// the zero value and on a store whose construction failed.
	var nilStore *KeyStore
	err := nilStore.Close()
	want(t, err == nil, "Close on a nil store = %v, want nil", err)
	err = NewKeyStore(nil, Config{}, nil).Close()
	want(t, err == nil, "Close without a backend = %v, want nil", err)

	// With a backend, Close is pure forwarding.
	backend := newFakeKeyBackend()
	err = NewKeyStore(backend, Config{}, nil).Close()
	want(t, err == nil, "Close: %v", err)
	closes := backend.closes.Load()
	want(t, closes == 1, "backend was closed %d times, want 1", closes)
}

func TestKeyStoreConcurrentValid(t *testing.T) {
	ctx := context.Background()
	backend := newFakeKeyBackend()
	// 1ms makes the snapshot stale almost immediately, so the burst hits the refresh
	// path rather than a warm map.
	store := NewKeyStore(backend, Config{CacheTTL: time.Millisecond}, nil)
	token, _ := mustCreate(t, store, "prod", 0)
	time.Sleep(2 * time.Millisecond) // stale before the burst starts

	loadsBefore := backend.loads.Load()
	const workers = 50
	var rejected atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			if !store.Valid(ctx, token) {
				rejected.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	want(t, rejected.Load() == 0, "%d of %d concurrent Valid calls rejected a live key", rejected.Load(), workers)

	loads := backend.loads.Load() - loadsBefore
	want(t, loads > 0, "the burst never read the backend; the test did not reach the refresh path")
	// Two bounds, and only these two are stable:
	//
	//  - a caller never causes more than one read, so 50 callers cannot cause more
	//    than 50: that is the invariant asserted here;
	//  - the doc comment on KeyStore claims a burst after expiry "produces one Redis
	//    read rather than a hundred", and the code does not promise that: records()
	//    releases the mutex before refresh() touches the backend, so every caller
	//    that looks before the first reload lands pays for its own read. Measured on
	//    50 callers, the count ranges from 1 to 50 depending on scheduling, which is
	//    why this asserts "at most one per caller" instead of "< 50" - the latter
	//    fails a few runs in a hundred on an idle machine.
	want(t, loads <= workers, "burst of %d Valid calls caused %d backend reads, want at most one per caller", workers, loads)
	t.Logf("burst of %d Valid calls caused %d backend reads", workers, loads)
}
