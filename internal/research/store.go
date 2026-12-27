package research

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store persists jobs in Redis with a TTL.
type Store struct {
	rdb *redis.Client
	ttl time.Duration
}

// NewStore builds a Redis-backed store. The connection is lazy: creation does
// not fail when Redis is down; Ping decides availability per request.
func NewStore(redisURL string, ttl time.Duration) (*Store, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opts.MaxRetries = 1
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 500 * time.Millisecond
	opts.WriteTimeout = 500 * time.Millisecond
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Store{rdb: redis.NewClient(opts), ttl: ttl}, nil
}

func jobKey(id string) string { return "research:job:" + id }

// Save writes the job JSON.
func (s *Store) Save(ctx context.Context, job *Job) error {
	if s == nil {
		return ErrUnavailable
	}
	b, err := marshalJob(job)
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	return s.rdb.Set(c, jobKey(job.ID), b, s.ttl).Err()
}

// Get loads a job.
func (s *Store) Get(ctx context.Context, id string) (*Job, error) {
	if s == nil {
		return nil, ErrUnavailable
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	b, err := s.rdb.Get(c, jobKey(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	return unmarshalJob(b)
}

// storedJob is what actually goes into Redis.
//
// Job.Key carries json:"-", which is right for the API - a job body must never echo
// the key it was billed to - but wrong for storage: the worker reloads the job to run
// it, and without the key it cannot charge usage to the right caller, nor release the
// per-key slot it is holding. The wrapper keeps both properties: the API sees no key,
// the store keeps one.
type storedJob struct {
	Job
	Key string `json:"key,omitempty"`
}

// marshalJob encodes a job for Redis, keeping the key the API hides.
func marshalJob(job *Job) ([]byte, error) {
	if job == nil {
		return nil, errors.New("nil job")
	}
	return json.Marshal(storedJob{Job: *job, Key: job.Key})
}

// unmarshalJob decodes a stored job. A record written before the key was persisted has
// no "key" field; it decodes with Key == "" and the caller treats that as "unknown
// owner", which is exactly what the counter code has to tolerate.
func unmarshalJob(b []byte) (*Job, error) {
	var stored storedJob
	if err := json.Unmarshal(b, &stored); err != nil {
		return nil, err
	}
	job := stored.Job
	job.Key = stored.Key
	return &job, nil
}

// Ping reports store availability.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil {
		return ErrUnavailable
	}
	c, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	return s.rdb.Ping(c).Err()
}

// Close releases Redis connections.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.rdb.Close()
}
