package extract

import (
	"context"
	"time"
)

// Snapshot extraction is cache-only: it may serve a page fetched on or before the
// snapshot day and must never fetch a live one. The cutoff lives in the context so
// the cache lookup can enforce it where the page record (and its fetch time) is.

type snapshotCtxKey struct{}

// WithSnapshotCutoff marks the request as a snapshot read at t.
func WithSnapshotCutoff(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, snapshotCtxKey{}, t)
}

func snapshotCutoffFrom(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(snapshotCtxKey{}).(time.Time)
	return t, ok
}
