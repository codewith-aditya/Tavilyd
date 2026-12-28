package security

// Tests for the Postgres key backend.
//
// They need a real server: the behaviour that matters is in the SQL - the upsert, the
// partial index, the NULL handling - and a fake would only assert that the fake works.
// Set TAVILYD_TEST_POSTGRES_URL to a scratch database; without it these skip, so
// `go test ./...` stays dependency-free.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func postgresForTest(t *testing.T) *PostgresKeyBackend {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TAVILYD_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("TAVILYD_TEST_POSTGRES_URL is not set")
	}
	backend, err := NewPostgresKeyBackend(context.Background(), dsn, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		// The database is a scratch one, and a leftover row would make the next run's
		// assertions depend on order.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = backend.db.ExecContext(ctx, "TRUNCATE "+keyTable)
		_ = backend.Close()
	})
	return backend
}

func TestPostgresKeyBackendRoundTrip(t *testing.T) {
	b := postgresForTest(t)
	ctx := context.Background()

	created := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	rec := KeyRecord{
		ID:             "0123456789abcdef",
		Label:          "acme-prod",
		CreatedAt:      created,
		CreditLimit:    250,
		RateLimitRPS:   2.5,
		RateLimitBurst: 10,
	}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := b.Load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got, ok := loaded[rec.ID]
	if !ok {
		t.Fatalf("record missing from load: %+v", loaded)
	}
	if got.Label != "acme-prod" || got.CreditLimit != 250 {
		t.Fatalf("loaded %+v, want the saved label and limit", got)
	}
	// The per-key rate limit is a column, so the round trip is the only place a wrong
	// column type or a forgotten scan target shows up.
	if got.RateLimitRPS != 2.5 || got.RateLimitBurst != 10 {
		t.Fatalf("loaded rate limit %v/%d, want 2.5/10", got.RateLimitRPS, got.RateLimitBurst)
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("created_at = %s, want %s", got.CreatedAt, created)
	}
	// A never-seen key must come back with a zero LastSeen, not a NULL-ish epoch.
	if !got.LastSeen.IsZero() {
		t.Fatalf("last_seen = %s, want zero for a key that was never used", got.LastSeen)
	}
	if got.Revoked {
		t.Fatal("a fresh record is revoked")
	}
}

// TestPostgresKeyBackendMigratesAnOlderTable is the "do not break existing DBs" half
// of adding the two columns: a table created before per-key rate limits existed must
// gain them on the next start, keep its rows, and read them back as "inherit".
func TestPostgresKeyBackendMigratesAnOlderTable(t *testing.T) {
	b := postgresForTest(t)
	ctx := context.Background()

	old := KeyRecord{
		ID: "aaaabbbbccccdddd", Label: "legacy", CreatedAt: time.Now().UTC(), CreditLimit: 42,
		RateLimitRPS: 3, RateLimitBurst: 7,
	}
	if err := b.Save(ctx, old); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Drop the columns: that is exactly the shape of a database whose api_keys table
	// was created by an older release.
	if _, err := b.db.ExecContext(ctx,
		"ALTER TABLE "+keyTable+" DROP COLUMN rate_limit_rps, DROP COLUMN rate_limit_burst"); err != nil {
		t.Fatalf("drop columns: %v", err)
	}

	// Two migrations, because the ALTER runs on every start and must stay idempotent.
	for i := 0; i < 2; i++ {
		if err := b.migrate(ctx); err != nil {
			t.Fatalf("migrate %d: %v", i+1, err)
		}
	}

	got := mustLoadOne(t, b, old.ID)
	if got.Label != "legacy" || got.CreditLimit != 42 {
		t.Fatalf("the migration lost the existing row: %+v", got)
	}
	if got.RateLimitRPS != 0 || got.RateLimitBurst != 0 {
		t.Fatalf("a migrated row reads %v/%d, want 0/0 (inherit the service budget)",
			got.RateLimitRPS, got.RateLimitBurst)
	}

	// And the new columns are usable afterwards.
	got.RateLimitRPS, got.RateLimitBurst = 1.5, 3
	if err := b.Save(ctx, got); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	if reread := mustLoadOne(t, b, old.ID); reread.RateLimitRPS != 1.5 || reread.RateLimitBurst != 3 {
		t.Fatalf("re-read %v/%d, want 1.5/3", reread.RateLimitRPS, reread.RateLimitBurst)
	}
}

// Save is an upsert: the revoke path depends on it replacing the record.
func TestPostgresKeyBackendUpsert(t *testing.T) {
	b := postgresForTest(t)
	ctx := context.Background()

	rec := KeyRecord{ID: "aaaabbbbccccdddd", Label: "old", CreatedAt: time.Now().UTC()}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatalf("save: %v", err)
	}

	rec.Label = "new"
	rec.Revoked = true
	rec.RevokedAt = time.Now().UTC()
	rec.LastSeen = time.Now().UTC()
	if err := b.Save(ctx, rec); err != nil {
		t.Fatalf("second save: %v", err)
	}

	loaded, err := b.Load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("upsert created %d rows, want 1", len(loaded))
	}
	got := loaded[rec.ID]
	if got.Label != "new" || !got.Revoked || got.RevokedAt.IsZero() {
		t.Fatalf("upsert did not replace the record: %+v", got)
	}
}

// TouchSeen must touch one column. If it is ever "simplified" into a Save, a
// background timestamp write can clear a revocation - the exact bug the Redis backend
// needed a separate hash for.
func TestPostgresTouchSeenDoesNotDisturbTheRecord(t *testing.T) {
	b := postgresForTest(t)
	ctx := context.Background()

	rec := KeyRecord{ID: "1111222233334444", Label: "keep-me", CreatedAt: time.Now().UTC(), CreditLimit: 42}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := b.TouchSeen(ctx, rec.ID, time.Now().UTC()); err != nil {
		t.Fatalf("touch: %v", err)
	}

	got := mustLoadOne(t, b, rec.ID)
	if got.LastSeen.IsZero() {
		t.Fatal("TouchSeen did not record last_seen")
	}
	if got.Label != "keep-me" || got.CreditLimit != 42 || got.Revoked {
		t.Fatalf("TouchSeen disturbed the record: %+v", got)
	}

	// Revoke, then touch again: the revocation must survive.
	if err := b.Save(ctx, KeyRecord{ID: rec.ID, Label: "keep-me", CreatedAt: rec.CreatedAt, Revoked: true, RevokedAt: time.Now().UTC(), CreditLimit: 42}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if err := b.TouchSeen(ctx, rec.ID, time.Now().UTC()); err != nil {
		t.Fatalf("touch after revoke: %v", err)
	}
	got = mustLoadOne(t, b, rec.ID)
	if !got.Revoked {
		t.Fatal("a last_seen write resurrected a revoked key")
	}
}

func TestPostgresKeyBackendDelete(t *testing.T) {
	b := postgresForTest(t)
	ctx := context.Background()

	rec := KeyRecord{ID: "deadbeefdeadbeef", Label: "gone", CreatedAt: time.Now().UTC()}
	if err := b.Save(ctx, rec); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := b.Delete(ctx, rec.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// Deleting something that is not there is not an error: the cleanup path must be
	// safe to re-run.
	if err := b.Delete(ctx, rec.ID); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	loaded, err := b.Load(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, ok := loaded[rec.ID]; ok {
		t.Fatal("deleted record is still listed")
	}
}

func TestPostgresKeyBackendRejectsEmptyID(t *testing.T) {
	b := postgresForTest(t)
	if err := b.Save(context.Background(), KeyRecord{Label: "no id"}); err == nil {
		t.Fatal("Save accepted a record without an id")
	}
}

// The store on top of the backend: this is the seam that has to stay identical to the
// Redis one, so it is exercised end to end rather than through the backend alone.
func TestKeyStoreOverPostgres(t *testing.T) {
	b := postgresForTest(t)
	store := NewKeyStore(b, Config{Prefix: "tvly-", CacheTTL: 20 * time.Millisecond, MaxKeys: 10}, nil)
	ctx := context.Background()

	token, rec, err := store.Create(ctx, "acme", 10)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(token, "tvly-") || rec.ID != Fingerprint(token) {
		t.Fatalf("created %q with id %q", token, rec.ID)
	}
	if !store.Valid(ctx, token) {
		t.Fatal("a freshly created key is not valid")
	}

	revoked, err := store.Revoke(ctx, rec.ID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if !revoked.Revoked {
		t.Fatal("revoke returned a live record")
	}
	if store.Valid(ctx, token) {
		t.Fatal("a revoked key is still valid")
	}

	// Revoking twice is idempotent, exactly as with Redis.
	again, err := store.Revoke(ctx, rec.ID)
	if err != nil || !again.RevokedAt.Equal(revoked.RevokedAt) {
		t.Fatalf("second revoke changed the record: %v %v", again.RevokedAt, revoked.RevokedAt)
	}

	// The per-key cap counts revoked records too, same as the Redis backend.
	for i := 0; i < 9; i++ {
		if _, _, err := store.Create(ctx, "fill", 0); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, _, err := store.Create(ctx, "over", 0); !errors.Is(err, ErrKeyStoreFull) {
		t.Fatalf("create past the cap = %v, want ErrKeyStoreFull", err)
	}
}

func mustLoadOne(t *testing.T, b *PostgresKeyBackend, id string) KeyRecord {
	t.Helper()
	loaded, err := b.Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	rec, ok := loaded[id]
	if !ok {
		t.Fatalf("record %q missing", id)
	}
	return rec
}
