package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/research"
)

// streamStub emits research events on a timer so a test can hold an SSE
// connection open for longer than the server's write timeout.
type streamStub struct {
	interval time.Duration
	events   int
	// hold makes the stream silent for this long before the first event, which is
	// what a long research stage looks like to the client.
	hold time.Duration
}

func (s *streamStub) Create(ctx context.Context, job *research.Job) (<-chan research.Event, func(), error) {
	ch := make(chan research.Event)
	go func() {
		defer close(ch)
		if s.hold > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.hold):
			}
		}
		for i := 0; i < s.events; i++ {
			if s.interval > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(s.interval):
				}
			}
			select {
			case <-ctx.Done():
				return
			case ch <- research.Event{Type: "progress", Stage: fmt.Sprintf("round-%d", i)}:
			}
		}
	}()
	return ch, func() {}, nil
}

func (s *streamStub) Get(context.Context, string) (*research.Job, error) {
	return nil, research.ErrNotFound
}

func (s *streamStub) Cancel(string) {}

// startStreamServer serves the real router through an http.Server with a short
// WriteTimeout, which is the setting that decides whether a long-lived stream
// survives.
func startStreamServer(t *testing.T, h http.Handler, writeTimeout time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: h, WriteTimeout: writeTimeout, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

// readSSE posts a streaming research request and counts the `data:` frames it
// receives within budget. It returns the frames and any read error.
func readSSE(t *testing.T, base string, body map[string]any, budget time.Duration) (int, error) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, base+"/research", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testKey)

	client := &http.Client{Timeout: budget + 2*time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		return 0, fmt.Errorf("content-type %q", ct)
	}

	frames := 0
	deadline := time.Now().Add(budget)
	reader := bufio.NewReader(resp.Body)
	for time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		if strings.HasPrefix(line, "data:") {
			frames++
		}
		if err != nil {
			// A closed stream is only an error if we did not get everything.
			return frames, err
		}
	}
	return frames, nil
}

// The bug this test was written for: WriteTimeout is an absolute deadline for the
// whole response, so a research stream that legitimately runs longer than
// HTTP_WRITE_TIMEOUT (30s by default, while research may run 90-300s) was cut
// mid-flight and the client saw a truncated event stream.
func TestResearchSSEOutlivesServerWriteTimeout(t *testing.T) {
	env := newTestEnv(t, nil)
	const events = 6
	env.srv.research = &streamStub{interval: 250 * time.Millisecond, events: events}
	base := startStreamServer(t, env.srv.Router(), 700*time.Millisecond)

	frames, err := readSSE(t, base, map[string]any{"input": "stream test", "model": "mini", "stream": true}, 4*time.Second)
	if frames < events {
		t.Fatalf("received %d of %d frames (read err: %v): the stream was cut by the server write timeout", frames, events, err)
	}
}

// A long silent stage (planning, a slow model call) must not kill the connection
// either: the heartbeat is 15s, so before the fix any quiet period beyond the
// write timeout dropped the stream.
func TestResearchSSESurvivesSilentStage(t *testing.T) {
	env := newTestEnv(t, nil)
	env.srv.research = &streamStub{interval: 0, events: 2, hold: 1200 * time.Millisecond}
	base := startStreamServer(t, env.srv.Router(), 400*time.Millisecond)

	frames, err := readSSE(t, base, map[string]any{"input": "silent stage", "model": "mini", "stream": true}, 4*time.Second)
	if frames < 2 {
		t.Fatalf("received %d frames after a quiet stage (read err: %v): the write deadline killed an idle stream", frames, err)
	}
}

// The non-streaming call must keep answering JSON; the deadline handling is only
// for event streams.
func TestResearchNonStreamStillReturnsJSON(t *testing.T) {
	env := newTestEnv(t, nil)
	env.srv.research = &streamStub{interval: 0, events: 1}
	ts := httptest.NewServer(env.srv.Router())
	defer ts.Close()

	res := env.post(t, "/research", map[string]any{"input": "json please", "model": "mini"}, testKey)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.body)
	}
	var body map[string]any
	if err := json.Unmarshal(res.body, &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, res.body)
	}
	if body["request_id"] == "" || body["request_id"] == nil {
		t.Fatalf("request_id missing: %s", res.body)
	}
}
