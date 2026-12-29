package main

// The wiring between config and the browsing runtime is small enough to be wrong
// in ways nothing else notices: a BROWSER_URL that is not a DevTools endpoint
// must mean "no browser", not "start the server with a pool that cannot connect",
// and the two browse counters must exist with no labels on them.

import (
	"testing"

	"github.com/astralabs/tavilyd/internal/observability"
)

func TestUsableCDPEndpoint(t *testing.T) {
	cases := map[string]bool{
		"ws://browser:9222":       true,
		"wss://browser.example/":  true,
		"http://127.0.0.1:9222":   true,
		"https://browser:9222":    true,
		"":                        false,
		"browser:9222":            false,
		"ws://":                   false,
		"file:///tmp/socket":      false,
		"chrome-untrusted://tabs": false,
	}
	for raw, want := range cases {
		if got := usableCDPEndpoint(raw); got != want {
			t.Errorf("usableCDPEndpoint(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestBrowseCountersRegisterWithoutLabels(t *testing.T) {
	metrics := observability.NewMetrics()
	counters := &browseCounters{}
	counters.register(metrics)
	counters.BrowseSteps(3)
	counters.BrowseFallback()

	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	want := map[string]float64{
		"tavilyd_browse_steps_total":    3,
		"tavilyd_browse_fallback_total": 1,
	}
	for _, family := range families {
		expected, ok := want[family.GetName()]
		if !ok {
			continue
		}
		delete(want, family.GetName())
		for _, metric := range family.GetMetric() {
			if labels := metric.GetLabel(); len(labels) != 0 {
				t.Fatalf("%s has labels %v; these counters are process-wide", family.GetName(), labels)
			}
			if got := metric.GetCounter().GetValue(); got != expected {
				t.Fatalf("%s = %v, want %v", family.GetName(), got, expected)
			}
		}
	}
	for name := range want {
		t.Fatalf("%s was not registered", name)
	}
}
