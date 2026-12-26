package main

// Tests for the request/process lifetime split.
//
// The bug this covers is invisible in a unit test of any one component: SIGTERM
// cancelled the context every request inherited, so `http.Server.Shutdown` - which
// exists precisely to let in-flight work finish - had nothing left to wait for. The
// deploy aborted the requests it claimed to drain, and the only symptom was a
// handful of truncated responses per restart.

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// TestNewRequestContextSurvivesSignal is the property itself: cancelling the signal
// context must leave the request context alone, and the returned cancel func must
// still be able to end it.
func TestNewRequestContextSurvivesSignal(t *testing.T) {
	signalCtx, cancelSignal := context.WithCancel(context.Background())
	requestCtx, stopRequests := newRequestContext(signalCtx)

	if requestCtx.Err() != nil {
		t.Fatal("the request context was already done before any signal")
	}
	cancelSignal()
	// The cancel func is asynchronous for any goroutine that is selecting on Done,
	// but Err() is immediate, so this is the honest check.
	if requestCtx.Err() != nil {
		t.Fatalf("cancelling the signal context cancelled the request context: %v", requestCtx.Err())
	}
	select {
	case <-requestCtx.Done():
		t.Fatal("the request context's Done channel closed on a signal")
	default:
	}

	// Values still flow through, so a request keeps whatever the signal context
	// carried (tracing, build metadata) without inheriting its cancellation.
	type key struct{}
	signalCtx2 := context.WithValue(context.Background(), key{}, "value")
	requestCtx2, stop2 := newRequestContext(signalCtx2)
	defer stop2()
	if got := requestCtx2.Value(key{}); got != "value" {
		t.Fatalf("request context lost the parent's values: %v", got)
	}

	stopRequests()
	select {
	case <-requestCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("stopRequests did not cancel the request context")
	}
}

// TestShutdownDrainsInFlightRequest runs the real thing: an http.Server whose
// BaseContext is the request context, a handler that finishes only when the test
// says so, and a Shutdown that is started after the "signal" fires. The request must
// complete successfully, and Shutdown must wait for it.
//
// The second subtest is the control: with the signal context as BaseContext - the
// old wiring - the same request dies as soon as the signal arrives, which is what
// made graceful shutdown a lie.
func TestShutdownDrainsInFlightRequest(t *testing.T) {
	cases := []struct {
		name          string
		baseFromRoot  bool
		wantCompleted bool
	}{
		{name: "request context (fixed)", baseFromRoot: false, wantCompleted: true},
		{name: "signal context (old bug)", baseFromRoot: true, wantCompleted: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rootCtx, cancelRoot := context.WithCancel(context.Background())
			requestCtx, stopRequests := newRequestContext(rootCtx)
			defer stopRequests()

			var (
				entered  = make(chan struct{})
				finish   = make(chan struct{})
				enterOne sync.Once
			)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enterOne.Do(func() { close(entered) })
				select {
				case <-finish:
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"status":"ok"}`)
				case <-r.Context().Done():
					// The connection is gone; nothing useful can be written.
					return
				}
			})

			srv := &http.Server{Handler: handler}
			if tc.baseFromRoot {
				srv.BaseContext = func(net.Listener) context.Context { return rootCtx }
			} else {
				srv.BaseContext = func(net.Listener) context.Context { return requestCtx }
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			go func() { _ = srv.Serve(ln) }()
			defer func() { _ = srv.Close() }()

			type result struct {
				status int
				body   string
				err    error
			}
			resCh := make(chan result, 1)
			go func() {
				resp, rerr := http.Get("http://" + ln.Addr().String() + "/slow")
				if rerr != nil {
					resCh <- result{err: rerr}
					return
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				resCh <- result{status: resp.StatusCode, body: string(body)}
			}()

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("the request never reached the handler")
			}

			// "SIGTERM": the process is going down, the request is not done.
			cancelRoot()

			shutdownDone := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				shutdownDone <- srv.Shutdown(ctx)
			}()

			if tc.wantCompleted {
				// The handler is still blocked, so a correct Shutdown cannot have
				// finished yet. In the control case the handler is already gone, and
				// Shutdown returning immediately is the bug being demonstrated.
				select {
				case err := <-shutdownDone:
					t.Fatalf("Shutdown returned before the handler finished: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
			}

			close(finish)

			var got result
			select {
			case got = <-resCh:
			case <-time.After(2 * time.Second):
				t.Fatal("the request never completed")
			}
			select {
			case err := <-shutdownDone:
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Shutdown never returned after the handler finished")
			}

			// The marker body is the discriminator, not the status code: a handler
			// that returns after its context died writes no header, so net/http turns
			// it into an empty 200. Only a request that actually got to finish carries
			// the handler's body.
			if tc.wantCompleted {
				if got.err != nil {
					t.Fatalf("the request was aborted by the shutdown: %v", got.err)
				}
				if got.status != http.StatusOK || got.body != `{"status":"ok"}` {
					t.Fatalf("drained request answered %d %q, want 200 with the handler body", got.status, got.body)
				}
				return
			}
			if got.body == `{"status":"ok"}` {
				t.Fatalf("the signal-context wiring still let the handler finish: the test no longer reproduces the bug")
			}
		})
	}
}

// TestStopRequestsCancelsStreamingWork covers the end of the drain: a handler that
// outlives the shutdown window must be cancelled by stopRequests, otherwise the
// process waits for a stream nobody is reading.
func TestStopRequestsCancelsStreamingWork(t *testing.T) {
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	requestCtx, stopRequests := newRequestContext(rootCtx)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 100; i++ {
			if _, err := io.WriteString(w, "data: tick\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})

	srv := &http.Server{
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return requestCtx },
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, rerr := http.Get("http://" + ln.Addr().String() + "/stream")
		if rerr != nil {
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	time.Sleep(80 * time.Millisecond) // let the stream start
	cancelRoot()
	// The signal must not stop the stream; only the drain ending does.
	if requestCtx.Err() != nil {
		t.Fatal("the stream was cancelled by the signal instead of by the drain")
	}
	stopRequests()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stopRequests did not end the stream")
	}
}

// Guard against the helper being "simplified" back into the bug: it must not return
// the signal context itself.
func TestNewRequestContextIsNotTheSignalContext(t *testing.T) {
	signalCtx, cancelSignal := context.WithCancel(context.Background())
	defer cancelSignal()
	requestCtx, stopRequests := newRequestContext(signalCtx)
	defer stopRequests()
	if requestCtx == signalCtx {
		t.Fatal("newRequestContext returned the signal context: a SIGTERM would cancel every request")
	}
}
