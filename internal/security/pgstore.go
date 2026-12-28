package security

// A Postgres backend for the key store.
//
// Redis is a cache. Keeping identity in it works until the cache is flushed, the
// instance is replaced, or someone runs FLUSHALL on the wrong database - at which
// point every customer's key stops existing. The roadmap item that fixes that is
// "Postgres for keys and audit", and this file is the key half of it: the same
// KeyBackend interface, backed by a table with the constraints a system of record
// needs (a primary key on the id, NOT NULL labels, timestamps that survive a restart).
//
// Nothing above this layer changes. KeyStore, the /keys handlers and the
// fingerprint-as-id rule are untouched: the interface was built for exactly two
// implementations from the beginning.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver
)

// keyTable is the single table the backend owns.
//
// One table, not a schema per feature: a key is a row, and a revocation is a column
// on that row, which is what makes "what does this key look like right now" a single
// SELECT instead of a reconstruction from events.
const keyTable = "api_keys"

// keySchema is applied on startup. It is written to be idempotent so a container that
// restarts ten times does not need a migration system to be correct; a real migration
// tool becomes worthwhile the moment a column has to change shape, not before.
const keySchema = `
CREATE TABLE IF NOT EXISTS ` + keyTable + ` (
    id           text        PRIMARY KEY,
    label        text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen    timestamptz,
    revoked      boolean     NOT NULL DEFAULT false,
    revoked_at   timestamptz,
    credit_limit bigint      NOT NULL DEFAULT 0,
    rate_limit_rps   double precision NOT NULL DEFAULT 0,
    rate_limit_burst integer          NOT NULL DEFAULT 0
);
-- A table created before per-key rate limits existed has neither column. ALTER ...
-- ADD COLUMN IF NOT EXISTS is what keeps this file's "run it on every start" model
-- working for those databases without introducing a migration tool.
ALTER TABLE ` + keyTable + ` ADD COLUMN IF NOT EXISTS rate_limit_rps double precision NOT NULL DEFAULT 0;
ALTER TABLE ` + keyTable + ` ADD COLUMN IF NOT EXISTS rate_limit_burst integer NOT NULL DEFAULT 0;
-- "Which keys are live" is the query an operator runs, and revoked rows are kept for
-- the history, so the index is partial.
CREATE INDEX IF NOT EXISTS api_keys_live_idx ON ` + keyTable + ` (id) WHERE NOT revoked;
`

// PostgresKeyBackend stores key records in Postgres.
type PostgresKeyBackend struct {
	db  *sql.DB
	log *slog.Logger
}

// NewPostgresKeyBackend opens the pool, verifies the connection and applies the
// schema. A failure here is fatal at startup on purpose: a service that cannot reach
// its identity store should not accept traffic and hand out keys it cannot persist.
func NewPostgresKeyBackend(ctx context.Context, dsn string, log *slog.Logger) (*PostgresKeyBackend, error) {
	if dsn == "" {
		return nil, errors.New("postgres url is empty")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres open: %w", err)
	}
	// A handful of connections is plenty: the store reads everything once per
	// KEY_CACHE_TTL and writes on create/revoke, not per request.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres ping: %w", err)
	}

	b := &PostgresKeyBackend{db: db, log: log}
	if err := b.migrate(pingCtx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return b, nil
}

// migrate applies the idempotent schema.
func (b *PostgresKeyBackend) migrate(ctx context.Context) error {
	if _, err := b.db.ExecContext(ctx, keySchema); err != nil {
		return fmt.Errorf("postgres schema: %w", err)
	}
	return nil
}

// Load returns every record keyed by id.
//
// A revoked record is returned too: revocation is a fact to display, not a deletion,
// and the caller decides what to do with it.
func (b *PostgresKeyBackend) Load(ctx context.Context) (map[string]KeyRecord, error) {
	rows, err := b.db.QueryContext(ctx, `
		SELECT id, label, created_at, last_seen, revoked, revoked_at, credit_limit,
		       rate_limit_rps, rate_limit_burst
		FROM `+keyTable)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]KeyRecord, 64)
	for rows.Next() {
		var (
			rec       KeyRecord
			lastSeen  sql.NullTime
			revokedAt sql.NullTime
		)
		if err := rows.Scan(&rec.ID, &rec.Label, &rec.CreatedAt, &lastSeen, &rec.Revoked, &revokedAt,
			&rec.CreditLimit, &rec.RateLimitRPS, &rec.RateLimitBurst); err != nil {
			return nil, err
		}
		if lastSeen.Valid {
			rec.LastSeen = lastSeen.Time.UTC()
		}
		if revokedAt.Valid {
			rec.RevokedAt = revokedAt.Time.UTC()
		}
		rec.CreatedAt = rec.CreatedAt.UTC()
		out[rec.ID] = rec
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Save writes one record, replacing any previous value for rec.ID.
//
// ON CONFLICT DO UPDATE rather than an upsert helper: the key store treats Save as
// "this is the record now", and the revoke path depends on that being true.
func (b *PostgresKeyBackend) Save(ctx context.Context, rec KeyRecord) error {
	if rec.ID == "" {
		return errors.New("postgres key store: empty id")
	}
	_, err := b.db.ExecContext(ctx, `
		INSERT INTO `+keyTable+` (id, label, created_at, last_seen, revoked, revoked_at, credit_limit,
		                          rate_limit_rps, rate_limit_burst)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			label        = EXCLUDED.label,
			created_at   = EXCLUDED.created_at,
			last_seen    = EXCLUDED.last_seen,
			revoked      = EXCLUDED.revoked,
			revoked_at   = EXCLUDED.revoked_at,
			credit_limit = EXCLUDED.credit_limit,
			rate_limit_rps   = EXCLUDED.rate_limit_rps,
			rate_limit_burst = EXCLUDED.rate_limit_burst`,
		rec.ID, rec.Label, truncMicro(rec.CreatedAt), nullTime(rec.LastSeen), rec.Revoked, nullTime(rec.RevokedAt),
		rec.CreditLimit, rec.RateLimitRPS, rec.RateLimitBurst)
	return err
}

// TouchSeen updates only the last_seen column.
//
// This is the whole reason KeyBackend has an optional SeenBackend half: with Redis a
// field-level write had to be invented to stop a background timestamp from undoing a
// revocation. Here it is free, and this implementation must not be "simplified" into
// a Save call, or that bug comes back in a new place.
func (b *PostgresKeyBackend) TouchSeen(ctx context.Context, id string, at time.Time) error {
	if id == "" {
		return nil
	}
	_, err := b.db.ExecContext(ctx, `UPDATE `+keyTable+` SET last_seen = $2 WHERE id = $1`, id, truncMicro(at))
	return err
}

// Delete removes a record permanently. The API revokes; this is the manual cleanup
// path.
func (b *PostgresKeyBackend) Delete(ctx context.Context, id string) error {
	_, err := b.db.ExecContext(ctx, `DELETE FROM `+keyTable+` WHERE id = $1`, id)
	return err
}

// Ping reports whether the database answers, for the health endpoint.
func (b *PostgresKeyBackend) Ping(ctx context.Context) error {
	if b == nil || b.db == nil {
		return ErrKeyStoreUnavailable
	}
	return b.db.PingContext(ctx)
}

// Close releases the pool.
func (b *PostgresKeyBackend) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}

// truncMicro matches the precision Postgres stores.
//
// timestamptz keeps microseconds; Go keeps nanoseconds. Without this the record you
// read back is not the record you wrote - an idempotent revoke starts reporting a
// different RevokedAt, and any equality check on a timestamp becomes a coin toss.
func truncMicro(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Microsecond)
}

// nullTime maps the zero time to NULL so "never seen" is distinguishable from "seen
// at the zero time", which is not a real moment.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}
