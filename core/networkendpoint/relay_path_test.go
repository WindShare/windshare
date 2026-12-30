package networkendpoint

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

func TestNormalizeRelayPreservesPathEscapesAcrossLiteralBytes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "ascii-quote-with-encoded-slash",
			raw:  `https://relay.example/a"%2Fb`,
			want: "wss://relay.example/a%22%2Fb/v2/ws",
		},
		{
			name: "ascii-braces-with-encoded-slash",
			raw:  "https://relay.example/a{x}%2Fb",
			want: "wss://relay.example/a%7Bx%7D%2Fb/v2/ws",
		},
		{
			name: "ascii-angles-and-backtick-keep-escape-case",
			raw:  "https://relay.example/<a`>%2fb%41",
			want: "wss://relay.example/%3Ca%60%3E%2fb%41/v2/ws",
		},
		{
			name: "raw-utf8-with-subdelims",
			raw:  "https://relay.example/é(beta)'",
			want: "wss://relay.example/%C3%A9(beta)'/v2/ws",
		},
		{
			name: "raw-utf8-with-apostrophe",
			raw:  "https://relay.example/é's",
			want: "wss://relay.example/%C3%A9's/v2/ws",
		},
		{
			name: "raw-utf8-with-braces-and-encoded-slash",
			raw:  "https://relay.example/é{x}%2Fy",
			want: "wss://relay.example/%C3%A9%7Bx%7D%2Fy/v2/ws",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeRelay(tc.raw)
			if err != nil {
				t.Fatalf("NormalizeRelay(%q) failed: %v", tc.raw, err)
			}
			if got.DialURL != tc.want || got.IdentityURL != tc.want {
				t.Fatalf("NormalizeRelay(%q) = dial %q identity %q, want %q", tc.raw, got.DialURL, got.IdentityURL, tc.want)
			}
			assertRelayPathInvariants(t, tc.raw, got)
		})
	}

	// Distinct mounts must not collapse to the same identity.
	encodedSlash, err := NormalizeRelay("https://relay.example/é%2Fx")
	if err != nil {
		t.Fatalf("NormalizeRelay(encoded slash): %v", err)
	}
	literalSlash, err := NormalizeRelay("https://relay.example/é/x")
	if err != nil {
		t.Fatalf("NormalizeRelay(literal slash): %v", err)
	}
	if encodedSlash.IdentityURL == literalSlash.IdentityURL || encodedSlash.Identity == literalSlash.Identity {
		t.Fatalf("distinct mounts collapsed to the same identity: %q vs %q", encodedSlash.IdentityURL, literalSlash.IdentityURL)
	}
}

func TestRelayBaseFormsKeepReadableMountsAndSeparateAmbiguousTargets(t *testing.T) {
	const origin = "https://RELAY.example:0443"
	const query = "?route=a%2fb"
	if RelayBasePaths(origin+"/a|b^"+query).Published != origin+"/a%7Cb%5E"+query {
		t.Fatal("browser-dependent literals leaked into a published mount")
	}
	for _, tc := range []struct{ raw, stored, legacy string }{
		{"/文件", "/文件", "/文件"},
		{"/文件%20夹", "/文件%20夹", "/文件%20夹"},
		{"/a%2fb", "/a%2fb", "/a%2fb"},
		{"/a|b^", "/a|b^", "/a|b^"},
		{"/é%2Fx", "/%C3%A9%2Fx", "/%C3%A9/x"},
		{"/é's", "/%C3%A9's", "/%C3%A9%27s"},
		{"/a{x}%41", "/a%7Bx%7D%41", "/a%7Bx%7DA"},
	} {
		forms := RelayBasePaths(origin + tc.raw + query)
		if forms.Stored != origin+tc.stored+query || forms.Legacy != origin+tc.legacy+query ||
			forms.Ambiguous() != (tc.stored != tc.legacy) {
			t.Errorf("unexpected forms for %q: %+v", tc.raw, forms)
		}
	}
}

func TestWebSocketRepairUsesOnlyLiteralSeparators(t *testing.T) {
	const base = "wss://relay.example/é%2fx"
	const target = "wss://relay.example/%C3%A9%2fx"
	address := base + WebSocketPath + "?route=private"
	hint, ok := WebSocketBaseHint(address)
	if !ok || hint.URL() != target {
		t.Fatalf("wrong mount or routing query in repair hint: %q", hint.URL())
	}
	httpBase, err := RelayHTTPBase(address)
	if err != nil || httpBase.String() != "https://relay.example/%C3%A9%2fx?route=private" {
		t.Fatalf("reverse mapping lost the route: %v, %v", httpBase, err)
	}
	for _, raw := range []string{"https://relay.example/é/v2%2Fws", "https://relay.example/é%2Fv2/ws"} {
		if _, ok := WebSocketBaseHint(raw); ok {
			t.Errorf("encoded separator in %q triggered a false missing-route verdict", raw)
		}
	}
}

func TestNormalizeRelayPathRoundTripProperties(t *testing.T) {
	alphabet := []string{
		"a", "B", "-", ".", "~", "!", "'", "(", ")", "*", "+", ",", ";", "=", ":", "@", "[", "]", "$", "&",
		"é", "文", "😀", "%2F", "%2f", "%41", "%25", "%C3%A9", "%c3%a9",
		"{", "}", `"`, "<", ">", "`", "|", "^", "/", "%2e", "..", "%20",
	}
	rng := rand.New(rand.NewPCG(20261230, 1))
	accepted := 0
	for range 10000 {
		var pathBuilder strings.Builder
		pathBuilder.WriteByte('/')
		for range rng.IntN(8) {
			pathBuilder.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		rawPath := pathBuilder.String()
		raw := "https://relay.example" + rawPath
		if rng.IntN(3) == 0 {
			raw += "?token=x"
		}
		rel, err := NormalizeRelay(raw)
		if err != nil {
			continue
		}
		accepted++
		assertRelayPathInvariants(t, raw, rel)

		// Outside '|' and '^' (intentionally kept on Go's existing escaping),
		// the normalized mount path must match WHATWG path percent-encoding
		// while preserving every caller-written percent-escape verbatim.
		if !strings.ContainsAny(rawPath, "|^") {
			wantMount := strings.TrimSuffix(whatwgLikePathEncode(rawPath), "/")
			wantIdentity := "wss://relay.example" + wantMount + WebSocketPath
			if rel.IdentityURL != wantIdentity {
				t.Fatalf("NormalizeRelay(%q) identity = %q, want WHATWG-compatible %q", raw, rel.IdentityURL, wantIdentity)
			}
		}
	}
	if accepted == 0 {
		t.Fatal("expected fixed-seed corpus to exercise accepted relay URLs")
	}
}

func FuzzNormalizeRelayPathRoundTrip(f *testing.F) {
	for _, seed := range []string{
		"é%2Fx",
		"文件%2Fteam%41",
		"é/a%2fb",
		`a"%2Fb`,
		"a{x}%2Fb",
		"é(beta)'",
		"é's",
		"é{x}",
		"a|b",
		"é^",
		"é%2Fx?token=x",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, suffix string) {
		raw := "https://relay.example/" + suffix
		rel, err := NormalizeRelay(raw)
		if err != nil {
			return
		}
		assertRelayPathInvariants(t, raw, rel)
	})
}

func assertRelayPathInvariants(t *testing.T, raw string, rel Relay) {
	t.Helper()

	wire := RelayBasePaths(raw).Published
	if wire != raw {
		if portable, err := NormalizeRelay(wire); err != nil || portable != rel || RelayBasePaths(wire).Published != wire {
			t.Fatalf("portable spelling %q changed the route for %q: %v", wire, raw, err)
		}
	}

	parsedDial, err := url.Parse(rel.DialURL)
	if err != nil || parsedDial.String() != rel.DialURL {
		t.Fatalf("DialURL did not round-trip for %q: %q (parsed=%v err=%v)", raw, rel.DialURL, parsedDial, err)
	}
	parsedIdentity, err := url.Parse(rel.IdentityURL)
	if err != nil || parsedIdentity.String() != rel.IdentityURL {
		t.Fatalf("IdentityURL did not round-trip for %q: %q (parsed=%v err=%v)", raw, rel.IdentityURL, parsedIdentity, err)
	}

	base, err := RelayHTTPBase(rel.DialURL)
	if err != nil {
		t.Fatalf("RelayHTTPBase(%q) from %q failed: %v", rel.DialURL, raw, err)
	}
	again, err := NormalizeRelay(base.String())
	if err != nil {
		t.Fatalf("NormalizeRelay(RelayHTTPBase(%q) = %q) failed: %v", rel.DialURL, base.String(), err)
	}
	if again.DialURL != rel.DialURL || again.IdentityURL != rel.IdentityURL || again.Identity != rel.Identity {
		t.Fatalf("NormalizeRelay not idempotent via RelayHTTPBase for %q: got (%q, %q), want (%q, %q)",
			raw, again.DialURL, again.IdentityURL, rel.DialURL, rel.IdentityURL)
	}

	if strings.ContainsAny(rel.IdentityURL, "{}\"<>`|^") {
		t.Fatalf("IdentityURL %q for %q contains unescaped unsafe byte", rel.IdentityURL, raw)
	}
	for i := range len(rel.IdentityURL) {
		if rel.IdentityURL[i] >= 0x80 {
			t.Fatalf("IdentityURL %q for %q contains non-ASCII byte 0x%02x", rel.IdentityURL, raw, rel.IdentityURL[i])
		}
	}
}

// whatwgLikePathEncode models the WHATWG URL path percent-encode set for
// inputs already validated by NormalizeRelay (no whitespace, control bytes,
// backslashes, or '#' and excluding '|'/'^').
func whatwgLikePathEncode(rawPath string) string {
	var out strings.Builder
	for i := range len(rawPath) {
		b := rawPath[i]
		if b >= 0x80 || strings.IndexByte("\"<>`{}", b) >= 0 {
			fmt.Fprintf(&out, "%%%02X", b)
			continue
		}
		out.WriteByte(b)
	}
	return out.String()
}
