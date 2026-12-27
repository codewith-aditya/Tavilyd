package research

// The stored copy of a job has to carry the key the API hides.
//
// Job.Key is json:"-" so a job body never echoes a customer credential. Redis used to
// marshal the struct as-is, which meant the stored record had no key at all: a worker
// that reloaded it to run it got Key == "" and charged the per-key counter to the wrong
// entry, so the real key's slot never came back. These tests pin both halves of the
// contract: the API must not see a key, the store must.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMarshalJobKeepsKeyAndAPIHidesIt(t *testing.T) {
	job := &Job{
		ID:    "job-1",
		Input: "raft consensus",
		Model: "mini",
		Key:   "cust-abc123",
	}

	// What Redis gets: the key is there, otherwise a reload loses the owner.
	blob, err := marshalJob(job)
	if err != nil {
		t.Fatalf("marshalJob: %v", err)
	}
	if !strings.Contains(string(blob), `"key":"cust-abc123"`) {
		t.Fatalf("stored blob lost the key: %s", blob)
	}

	// What the API returns: the key is not there, and that must not change.
	apiBlob, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("api marshal: %v", err)
	}
	if strings.Contains(string(apiBlob), "cust-abc123") || strings.Contains(string(apiBlob), `"key"`) {
		t.Fatalf("API body leaked the key: %s", apiBlob)
	}
	if got := job.Key; got != "cust-abc123" {
		t.Fatalf("marshalJob mutated the live job: Key = %q", got)
	}
}

func TestUnmarshalJobRestoresKey(t *testing.T) {
	original := &Job{ID: "job-2", Input: "q", Model: "auto", Key: "cust-xyz"}
	blob, err := marshalJob(original)
	if err != nil {
		t.Fatalf("marshalJob: %v", err)
	}

	back, err := unmarshalJob(blob)
	if err != nil {
		t.Fatalf("unmarshalJob: %v", err)
	}
	if back.Key != "cust-xyz" {
		t.Fatalf("Key = %q after a round-trip, want cust-xyz", back.Key)
	}
	if back.ID != original.ID || back.Input != original.Input || back.Model != original.Model {
		t.Fatalf("round-trip lost fields: %+v", back)
	}
}

// A record written before the key was persisted has no "key" field. It has to decode
// without an error, with an empty key, so the caller can treat the owner as unknown
// instead of failing every job that predates the fix.
func TestUnmarshalJobLegacyRecordWithoutKey(t *testing.T) {
	legacy := []byte(`{"request_id":"job-3","input":"old","model":"mini","status":"pending"}`)
	job, err := unmarshalJob(legacy)
	if err != nil {
		t.Fatalf("unmarshalJob on a legacy record: %v", err)
	}
	if job.Key != "" {
		t.Fatalf("legacy record produced Key %q, want empty", job.Key)
	}
	if job.ID != "job-3" || job.Input != "old" {
		t.Fatalf("legacy record lost fields: %+v", job)
	}
}

func TestMarshalJobNil(t *testing.T) {
	if _, err := marshalJob(nil); err == nil {
		t.Fatal("marshalJob(nil) returned no error")
	}
}
