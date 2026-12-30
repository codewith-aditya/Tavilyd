package cache

import "testing"

func TestScreenshotKeyIdentity(t *testing.T) {
	base := ScreenshotKey("https://example.com/pricing", false, 1280)
	cases := []struct {
		name     string
		rawURL   string
		fullPage bool
		width    int
		same     bool
	}{
		{name: "identical", rawURL: "https://example.com/pricing", fullPage: false, width: 1280, same: true},
		{name: "host case", rawURL: "https://EXAMPLE.com/pricing", fullPage: false, width: 1280, same: true},
		{name: "scheme case", rawURL: "HTTPS://example.com/pricing", fullPage: false, width: 1280, same: true},
		{name: "surrounding space", rawURL: "  https://example.com/pricing  ", fullPage: false, width: 1280, same: true},
		// A different page, a different picture: path case is significant.
		{name: "path case", rawURL: "https://example.com/Pricing", fullPage: false, width: 1280, same: false},
		{name: "query", rawURL: "https://example.com/pricing?plan=pro", fullPage: false, width: 1280, same: false},
		{name: "width", rawURL: "https://example.com/pricing", fullPage: false, width: 640, same: false},
		{name: "full page", rawURL: "https://example.com/pricing", fullPage: true, width: 1280, same: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ScreenshotKey(tc.rawURL, tc.fullPage, tc.width)
			if same := got == base; same != tc.same {
				t.Fatalf("ScreenshotKey(%q, %v, %d) = %q; same as base = %v, want %v",
					tc.rawURL, tc.fullPage, tc.width, got, same, tc.same)
			}
		})
	}
}

func TestScreenshotKeyShape(t *testing.T) {
	key := ScreenshotKey("https://example.com/", true, 800)
	if len(key) != len("shot:")+64 {
		t.Fatalf("key %q has length %d, want %d", key, len(key), len("shot:")+64)
	}
	if key[:len("shot:")] != "shot:" {
		t.Fatalf("key %q does not carry the shot: prefix", key)
	}
	// A key that is not tied to the URL is a cache poisoning bug, not a style
	// problem: two hosts must never share an entry.
	if key == ScreenshotKey("https://other.example.com/", true, 800) {
		t.Fatal("two different hosts produced the same key")
	}
}
