// Package browse is a bounded browsing runtime: a research agent opens one URL,
// clicks and reads inside it, and every action is charged against a step cap and
// a wall-clock budget.
//
// The package is deliberately split into three pieces that can be tested apart:
//
//   - Policy decides what a session may do: which schemes, which hosts, which
//     addresses (through the same SSRF guard the extractor dials with), how much
//     text an observation may carry and whether that text looks like it is trying
//     to steer the model.
//   - Session is the browser: one Chromium tab (NewChromedpSession) or an
//     in-memory FakeSession for tests. A Session trusts its caller to have
//     validated the URL.
//   - Runner sequences the two, implements Session itself, and is the type an
//     agent should be handed: the caps cannot be skipped by calling the browser
//     directly, because the browser is not reachable from the Runner's methods.
//
// The runtime has no authentication, keeps no cookies between sessions, and uses
// one tab per session. It refuses form submissions, downloads and non-http(s)
// navigation; see docs/browse.md for the reasoning.
package browse
