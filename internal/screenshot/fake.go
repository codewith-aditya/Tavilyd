package screenshot

import (
	"context"
	"sync"
)

// FakeCapturer is the offline Capturer.
//
// It exists for the API tests and the capturer contract tests: configure the bytes
// or the error, then assert how many captures ran and what the last one asked for.
// The zero value is usable and returns a valid 1x1 PNG.
type FakeCapturer struct {
	mu    sync.Mutex
	png   []byte
	err   error
	calls int
	last  Request
}

// NewFakeCapturer returns a capturer that answers with a valid 1x1 PNG, so a test
// that only cares about status codes and caching still gets a real image.
func NewFakeCapturer() *FakeCapturer { return &FakeCapturer{png: tinyPNG()} }

// Capture records the request and returns the configured result.
func (f *FakeCapturer) Capture(_ context.Context, req Request) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = req
	if f.err != nil {
		return nil, f.err
	}
	// Hand out a copy: a caller that mutates the bytes must not corrupt the next
	// capture, which would make a cache-hit test pass for the wrong reason.
	out := make([]byte, len(f.png))
	copy(out, f.png)
	return out, nil
}

// SetPNG replaces the bytes Capture returns.
func (f *FakeCapturer) SetPNG(png []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.png = png
}

// SetError makes Capture fail with err. A nil err restores a successful capture.
func (f *FakeCapturer) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Calls reports how many captures ran.
func (f *FakeCapturer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// LastRequest reports the request of the most recent capture.
func (f *FakeCapturer) LastRequest() Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

// tinyPNG is a transparent 1x1 PNG: 70 bytes, and a real image that
// image/png decodes, so a test cannot pass on a hand-rolled header alone.
func tinyPNG() []byte {
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
		0x54, 0x78, 0xda, 0x63, 0x64, 0x60, 0xf8, 0x5f,
		0x0f, 0x00, 0x02, 0x87, 0x01, 0x80, 0xeb, 0x47,
		0xba, 0x92, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45,
		0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
}
