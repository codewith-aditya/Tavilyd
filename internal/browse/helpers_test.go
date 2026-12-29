package browse

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// fixedResolver answers every lookup with the same addresses, so the policy tests
// exercise the guard's decision without touching DNS. An offline test suite is a
// requirement, not a preference: the guard is the thing under test.
type fixedResolver struct {
	ips []net.IP
}

func (r fixedResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	out := make([]net.IPAddr, 0, len(r.ips))
	for _, ip := range r.ips {
		out = append(out, net.IPAddr{IP: ip})
	}
	return out, nil
}

// mappedResolver answers per host, for the cases where the address and the name
// have to disagree (a rebinding domain, or a seed the guard refuses).
type mappedResolver map[string][]net.IP

func (r mappedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	ips, ok := r[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	out := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.IPAddr{IP: ip})
	}
	return out, nil
}

// publicIP is example.com's long-standing address; it is public in every
// BlockedIP range list.
var publicIP = net.ParseIP("93.184.216.34")

// publicGuard resolves every host to a public address.
func publicGuard() *security.Guard {
	return security.NewGuardWithResolver(fixedResolver{ips: []net.IP{publicIP}}, false, time.Second, nil)
}

// privateGuard resolves every host to loopback, which is what a rebinding domain
// looks like to the guard.
func privateGuard() *security.Guard {
	return security.NewGuardWithResolver(fixedResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}}, false, time.Second, nil)
}

// loopbackGuard permits private addresses, the way the extractor's own tests talk
// to an httptest server.
func loopbackGuard() *security.Guard {
	return security.NewGuard(true, time.Second)
}

// testClock is a hand-wound clock: budget expiry is a property, and a test that
// sleeps 45 seconds to prove it is a test nobody runs.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func mustPolicy(t *testing.T, caps Caps, guard *security.Guard, opts ...Option) *Policy {
	t.Helper()
	pol, err := NewPolicy(caps, guard, opts...)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	return pol
}

func mustRunner(t *testing.T, sess Session, caps Caps, guard *security.Guard, opts ...Option) *Runner {
	t.Helper()
	r, err := NewRunner(sess, caps, guard, opts...)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}
