package security

import "testing"

func TestDetectPII(t *testing.T) {
	cases := []struct {
		name string
		text string
		want PIIType
		ok   bool
	}{
		{"plain query", "what is a kubernetes readiness probe", "", false},
		{"year and version", "go 1.23 release notes 2024", "", false},
		{"email", "reach me at aditya.wakharkar+tavily@example.com please", PIIEmail, true},
		{"phone with country code", "call +91 98765 43210 tomorrow", PIIPhone, true},
		{"phone with dashes", "dial 555-123-4567", PIIPhone, true},
		{"card with spaces", "card 4111 1111 1111 1111", PIICreditCard, true},
		{"card fails luhn", "order 1234 5678 9012 3456", "", false},
		{"ssn", "ssn 123-45-6789", PIISSN, true},
		{"iban", "pay to DE89370400440532013000", PIIIBAN, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := DetectPII(tc.text)
			if ok != tc.ok {
				t.Fatalf("DetectPII(%q) ok = %v, want %v (finding %v)", tc.text, ok, tc.ok, got)
			}
			if ok && got.Type != tc.want {
				t.Fatalf("DetectPII(%q) type = %s, want %s", tc.text, got.Type, tc.want)
			}
		})
	}
}
