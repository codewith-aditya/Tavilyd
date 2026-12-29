package browse

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/security"
)

// TestRunnerRefusesInternalAddresses proves the browsing tier goes through the
// same guard the extractor dials with: loopback, private ranges and the cloud
// metadata endpoints are refused before the browser is touched, so the refusal
// cannot be undone by the browser resolving the name differently.
func TestRunnerRefusesInternalAddresses(t *testing.T) {
	strict := security.NewGuard(false, time.Second)
	pages := map[string]FakePage{
		"http://127.0.0.1/":             {Title: "loopback", Text: "should never load"},
		"http://169.254.169.254/latest": {Title: "metadata", Text: "should never load"},
		"http://10.0.0.5/admin":         {Title: "private", Text: "should never load"},
		"http://100.100.100.200/latest": {Title: "alibaba metadata", Text: "should never load"},
	}
	cases := []string{
		"http://127.0.0.1/",
		"http://169.254.169.254/latest",
		"http://10.0.0.5/admin",
		"http://100.100.100.200/latest",
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			fake := NewFakeSession(pages)
			caps := Caps{MaxSteps: 3, Budget: time.Minute, MaxBytes: 1 << 20}.
				WithHosts("127.0.0.1", "169.254.169.254", "10.0.0.5", "100.100.100.200")
			runner := mustRunner(t, fake, caps, strict)
			// The allowlist above deliberately names the internal hosts: the
			// host rule passes, and the address rule is what must refuse.
			obs, err := runner.Open(context.Background(), raw)
			if !errors.Is(err, ErrSSRF) {
				t.Fatalf("Open(%s) error = %v, want ErrSSRF (obs %+v)", raw, err, obs)
			}
			if got := DenialKind(err); got != "ssrf" {
				t.Fatalf("denial kind = %q, want ssrf", got)
			}
			if len(fake.Calls()) != 0 {
				t.Fatalf("browser was driven before the guard answered: %+v", fake.Calls())
			}
			if runner.Steps() != 0 {
				t.Fatalf("a refused navigation must not be charged: steps = %d", runner.Steps())
			}
		})
	}
}

// TestRunnerRefusesHostnameResolvingToLoopback is the rebinding case: the URL is
// a name the allowlist accepted, but it resolves to an address the guard refuses.
func TestRunnerRefusesHostnameResolvingToLoopback(t *testing.T) {
	fake := NewFakeSession(map[string]FakePage{"http://rebind.test/": {Title: "internal"}})
	runner := mustRunner(t, fake, Caps{MaxSteps: 3, Budget: time.Minute, MaxBytes: 1 << 20}, privateGuard())
	_, err := runner.Open(context.Background(), "http://rebind.test/")
	if !errors.Is(err, ErrSSRF) {
		t.Fatalf("error = %v, want ErrSSRF", err)
	}
	if len(fake.Calls()) != 0 {
		t.Fatal("browser was driven for a refused name")
	}
}

// TestPolicyRespectsSSRFAllowlist is the other half of the contract: an operator
// that allowlists an internal target (for a private deployment or a test) must
// get through, with the same SSRF_ALLOWLIST the extractor uses.
func TestPolicyRespectsSSRFAllowlist(t *testing.T) {
	guard := security.NewGuard(false, time.Second)
	if err := guard.SetAllowlist([]string{"127.0.0.1"}); err != nil {
		t.Fatalf("SetAllowlist: %v", err)
	}
	fake := NewFakeSession(map[string]FakePage{
		"http://127.0.0.1:8080/internal": {Title: "internal", Text: "allowlisted"},
	})
	runner := mustRunner(t, fake, Caps{MaxSteps: 3, Budget: time.Minute, MaxBytes: 1 << 20}, guard)
	obs, err := runner.Open(context.Background(), "http://127.0.0.1:8080/internal")
	if err != nil {
		t.Fatalf("allowlisted target refused: %v", err)
	}
	if obs.Title != "internal" || obs.URL != "http://127.0.0.1:8080/internal" {
		t.Fatalf("observation = %+v", obs)
	}
	// A different internal address is still refused: the allowlist is a list,
	// not a switch.
	if _, err := runner.Open(context.Background(), "http://127.0.0.2:8080/internal"); err == nil {
		t.Fatal("a second internal address must still be refused")
	}
}

// TestRunnerValidatesRedirectTargetsAfterNavigation covers the hop the browser
// performs on its own: the seed page is allowed, the redirect target is not.
func TestRunnerValidatesRedirectTargetsAfterNavigation(t *testing.T) {
	fake := NewFakeSession(map[string]FakePage{
		"http://docs.example/":                     {Redirect: "http://169.254.169.254/latest/meta-data/"},
		"http://169.254.169.254/latest/meta-data/": {Title: "metadata", Text: "iam credentials"},
	})
	// publicGuard resolves names offline; literal internal addresses are still
	// refused by the guard's range list, which is what this test needs.
	runner := mustRunner(t, fake, Caps{MaxSteps: 3, Budget: time.Minute, MaxBytes: 1 << 20,
		AllowedHosts: []string{"docs.example", "169.254.169.254"}}, publicGuard())
	obs, err := runner.Open(context.Background(), "http://docs.example/")
	if !errors.Is(err, ErrSSRF) {
		t.Fatalf("error = %v, want ErrSSRF (obs %+v)", err, obs)
	}
	if obs.Text != "" {
		t.Fatalf("a refused navigation must not leak page text: %q", obs.Text)
	}
}

// TestRunnerRefusesRedirectToBlockedHost is the same hop refused one rule earlier:
// the redirect target is not on the allowlist at all.
func TestRunnerRefusesRedirectToBlockedHost(t *testing.T) {
	fake := NewFakeSession(map[string]FakePage{
		"http://docs.example/": {Redirect: "http://evil.test/"},
		"http://evil.test/":    {Title: "evil", Text: "payload"},
	})
	runner := mustRunner(t, fake, Caps{MaxSteps: 3, Budget: time.Minute, MaxBytes: 1 << 20}, publicGuard())
	_, err := runner.Open(context.Background(), "http://docs.example/")
	if !errors.Is(err, ErrHostBlocked) {
		t.Fatalf("error = %v, want ErrHostBlocked", err)
	}
}
