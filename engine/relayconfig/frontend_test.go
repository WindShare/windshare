package relayconfig

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/urlhost"
)

func TestFrontendValidationPreservesWebsiteAddress(t *testing.T) {
	for _, raw := range []string{
		"https://front.example", "https://front.example/app/", "http://localhost:38384", "http://[::1]:38384",
		"http://192.0.2.1:8080/app", "https://[2001:db8::1]:8443/app", "https://FRONT.EXAMPLE:0443/app",
		"http://my_host.local:8080",
		"https://m\u00fcnchen.de/app", "https://xn--mnchen-3ya.de/app",
		"https://front.example/\u5206\u4eab", "https://front.example/my%C2%A0app", "https://front.example/app%C2%85",
	} {
		if err := ValidateFrontURL(raw); err != nil {
			t.Fatalf("valid frontend %q: %v", raw, err)
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse valid frontend %q: %v", raw, err)
		}
		if origin, err := urlhost.Origin(parsed); err != nil || origin == "" {
			t.Fatalf("valid frontend %q did not yield canonical origin: (%q, %v)", raw, origin, err)
		}
	}
	for _, raw := range []string{
		"", "front.example", "/app", "//front.example", "wss://front.example", "https:///app",
		"https://\u00ad", "https://a\u200db.com", "https://xn--test.example", "https://\u00fc.com\uff1a8080",
		"http://[192.0.2.1]:8080", "https://[ws.example]", "https://[fe80::1%25eth0]", "https://[fe80::1%25eth0]:8080",
		"http://127.1", "http://2130706433", "http://192.0.2.1.", "http://0177.0.0.1", "http://0x7f.0.0.1",
		"https://relay.123", "https://192.0.2.256", "https://relay.0x10",
		"https://ws%20example.com", "https://ws%25example.com", "https://ws<example>.com", "https://ws]example.com",
		"https://user:password@front.example", "https://front.example?route=other", "https://front.example?",
		"https://front.example#key", "https://front.example#", " https://front.example", "https://front.example/has space",
		"https://front.example:0", "https://front.example:65536", "https://front.example:", "https://front.example:nope",
		"https://front.example\\other", "https://front.example/%invalid",
		// Copied-text whitespace and controls that capability construction trims
		// or percent-encodes into the path (see link.TrimCopiedText).
		"https://front.example/app\u0085",
		"https://front.example/app/\u0085",
		"https://front.example/app\ufeff",
		"\ufeffhttps://front.example/app",
		"https://front.example/app\u00a0",
		"https://front.example/app\u3000",
		"https://front.example/app\u2028",
		"https://front.example/app\u2029",
		"https://front.example/my\u00a0app",
	} {
		if !errors.Is(ValidateFrontURL(raw), ErrFrontURL) {
			t.Fatalf("invalid frontend accepted: %q", raw)
		}
		// Omission is useful for relay-only exports; a nonempty malformed address
		// must be rejected at import, before it can replace usable defaults.
		if raw != "" {
			encoded, _ := json.Marshal(raw)
			input := `{"front_url":` + string(encoded) + `,"profiles":[{"url":"https://relay.example"}]}`
			if _, err := Decode(strings.NewReader(input)); !errors.Is(err, ErrConfig) || !errors.Is(err, ErrFrontURL) {
				t.Fatalf("import lost frontend validation cause for %q: %v", raw, err)
			}
		}
	}
}

// A saved FrontURL that still carries U+0085 publishes /app%C2%85/<share-id>
// instead of /app/<share-id>. ValidateFrontURL must reject it before Save.
func TestFrontendValidationRejectsNELBeforeShareLinksEncodeIt(t *testing.T) {
	pkHash := make([]byte, link.PKHashBytes)
	readSecret := make([]byte, link.ReadSecretBytes)
	for i := range pkHash {
		pkHash[i] = byte(i + 1)
	}
	for i := range readSecret {
		readSecret[i] = byte(i + 50)
	}
	shareID, err := link.ShareIDForSenderKeyHash(pkHash)
	if err != nil {
		t.Fatal(err)
	}
	capability := link.Link{
		Suite:      link.SuiteSenderAuthenticated,
		ShareID:    shareID,
		PKHash:     pkHash,
		ReadSecret: readSecret,
		Relays:     []string{"https://relay.example"},
	}

	const dirty = "https://front.example/app\u0085"
	if ValidateFrontURL(dirty) == nil {
		t.Fatal("ValidateFrontURL accepted a FrontURL ending in U+0085")
	}
	published, err := capability.URL(dirty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(published, "/app%C2%85/") {
		t.Fatalf("U+0085 FrontURL did not encode into the share path: %q", published)
	}
	clean, err := capability.URL("https://front.example/app")
	if err != nil {
		t.Fatal(err)
	}
	if published == clean {
		t.Fatal("U+0085 FrontURL unexpectedly matched the clean share URL")
	}
}

func TestFrontendValidationClassifiesHostAndPortReasons(t *testing.T) {
	for _, test := range []struct {
		raw        string
		wantReason FailureReason
	}{
		{" https://front.example", ReasonFrontendWhitespace},
		{"wss://front.example", ReasonFrontendURLFormat},
		{"https://:", ReasonFrontendURLFormat},
		{"https://[bad]:", ReasonFrontendURLFormat},
		{"https://front.example:", ReasonFrontendEmptyPort},
		{"https://[::1]:", ReasonFrontendEmptyPort},
		{"https://b\u00fccher.example:", ReasonFrontendEmptyPort},
		{"https://front.example:0", ReasonFrontendInvalidPort},
		{"https://front.example:65536", ReasonFrontendInvalidPort},
		{"https://relay.123:", ReasonFrontendInvalidHost},
		{"https://[fe80::1%25eth0]:", ReasonFrontendInvalidHost},
		{"https://xn--test.example", ReasonFrontendInvalidHost},
		{"https://[fe80::1%25eth0]", ReasonFrontendInvalidHost},
		{"https://[fe80::1%25eth0]:8080", ReasonFrontendInvalidHost},
		{"https://ws<example>.com", ReasonFrontendInvalidHost},
		{"https://ws]example.com", ReasonFrontendInvalidHost},
		{"https://ws%25example.com", ReasonFrontendInvalidHost},
		{"http://127.1", ReasonFrontendInvalidHost},
		{"http://2130706433", ReasonFrontendInvalidHost},
		{"http://192.0.2.1.", ReasonFrontendInvalidHost},
		{"https://relay.123", ReasonFrontendInvalidHost},
		{"https://192.0.2.256", ReasonFrontendInvalidHost},
	} {
		t.Run(test.raw, func(t *testing.T) {
			err := ValidateFrontURL(test.raw)
			if !errors.Is(err, ErrFrontURL) {
				t.Fatalf("ValidateFrontURL(%q) = %v, want ErrFrontURL", test.raw, err)
			}
			desc, ok := DescribeError(err)
			if !ok || desc.Kind != FailureInvalidFront || desc.Detail().Reason != test.wantReason {
				t.Fatalf("DescribeError(%q) = (%+v, ok=%v, detail=%+v), want kind=%q reason=%q",
					test.raw, desc, ok, desc.Detail(), FailureInvalidFront, test.wantReason)
			}
		})
	}
}
