package link_test

import (
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/link"
)

func TestRelayHintOmissionPreservesEndpointSelection(t *testing.T) {
	for _, test := range []struct {
		name  string
		front string
		relay string
		omit  bool
	}{
		{"secure websocket", "https://relay.example", "wss://relay.example", true},
		{"secure HTTP", "https://relay.example", "https://relay.example/", true},
		{"local websocket", "http://localhost:5173", "ws://localhost:5173", true},
		{"default secure port", "https://RELAY.example:443", "wss://relay.example:0443/", true},
		{"default plain port", "http://relay.example:80", "ws://RELAY.example", true},
		{"frontend subpath", "https://relay.example/app", "wss://relay.example", true},
		{"IPv6", "http://[::1]:8484/app", "ws://[::1]:8484/", true},
		{"other host", "https://app.example", "wss://relay.example", false},
		{"other port", "https://relay.example", "wss://relay.example:8443", false},
		{"other security", "https://relay.example", "ws://relay.example", false},
		{"relay subpath", "https://relay.example/app", "wss://relay.example/app", false},
		{"invalid literal space", "https://relay.example", "wss://relay.example/é %2Fx", false},
		{"invalid backslash", "https://relay.example", "wss://relay.example/é\\%2Fx", false},
		{"relay query credentials", "https://relay.example", "wss://relay.example?token=abc", false},
		{"explicit empty query", "https://relay.example", "wss://relay.example?", false},
		{"encoded root path", "https://relay.example", "wss://relay.example/%2F", false},
		{"double slash", "https://relay.example", "wss://relay.example//", false},
		{"userinfo", "https://relay.example", "wss://user@relay.example", false},
		{"fragment", "https://relay.example", "wss://relay.example#", false},
		{"unsupported scheme", "https://relay.example", "ftp://relay.example", false},
		{"malformed URL", "https://relay.example", "wss://relay.example:bad", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			capability := newLink(test.relay)
			full, err := capability.URL(test.front)
			if err != nil {
				t.Fatal(err)
			}
			page, err := url.Parse(full)
			if err != nil {
				t.Fatal(err)
			}
			if page.Query().Has("r") == test.omit {
				t.Fatalf("relay omission=%v, URL=%s", test.omit, full)
			}
			bare, key, err := capability.SplitURL(test.front)
			if err != nil {
				t.Fatal(err)
			}
			splitBare, splitKey, err := link.Split(full)
			if err != nil || bare != splitBare || key != splitKey {
				t.Fatalf("split representations disagree: %v", err)
			}
			parsed, err := link.Parse(full)
			if err != nil {
				t.Fatal(err)
			}
			merged, err := link.Merge(bare, key)
			if err != nil || !reflect.DeepEqual(merged, parsed) {
				t.Fatalf("split-key relay resolution differs: %v", err)
			}
			if !slices.Equal(capability.Relays, []string{test.relay}) {
				t.Fatal("URL construction mutated the sender's relay configuration")
			}
			if !test.omit && !slices.Equal(parsed.Relays, capability.Relays) {
				t.Fatalf("explicit endpoint changed: %v", parsed.Relays)
			}
		})
	}
}

func TestRelayHintEscapesBrowserDependentLiteralsOnlyWhenNeeded(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/文件", "/文件"},
		{"/文件%20夹", "/文件%20夹"},
		{"/a|b^", "/a%7Cb%5E"},
		{"/文件%2fteam%41", "/文件%2fteam%41"},
		{"/é|%2Fx^?token=%2F/a", "/é%7C%2Fx%5E?token=%2F/a"},
	} {
		const base = "https://relay.example"
		full, err := newLink(base + tc.path).URL("https://share.example")
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := link.Parse(full)
		if err != nil || !slices.Equal(parsed.Relays, []string{base + tc.want}) {
			t.Fatalf("unexpected hint for %q: %v", tc.path, err)
		}
	}
}

func TestImplicitRelayUsesOnlyTheCapabilityOrigin(t *testing.T) {
	for _, test := range []struct {
		base string
		want string
	}{
		{"https://Relay.example:443/app", "https://relay.example"},
		{"http://localhost:080/app", "http://localhost"},
		{"http://localhost:5173/app", "http://localhost:5173"},
		{"https://[::1]:8443/app", "https://[::1]:8443"},
	} {
		t.Run(test.base, func(t *testing.T) {
			raw := test.base + "/" + testShareID + "?trace=1#" + testKey
			got, err := link.Parse(raw)
			if err != nil || !slices.Equal(got.Relays, []string{test.want}) {
				t.Fatalf("resolved relays=%v error=%v", got.Relays, err)
			}
		})
	}
}

func TestOriginHintPreservesRelayOrderAndSelection(t *testing.T) {
	for _, test := range []struct {
		name   string
		front  string
		relays []string
		hints  []string
		want   []string
	}{
		{
			"first", "https://SHARE.example:443/app",
			[]string{"wss://share.example/", "https://other.example"},
			[]string{"-", "other.example"},
			[]string{"https://share.example", "https://other.example"},
		},
		{
			"last", "http://localhost:8484/app",
			[]string{"https://other.example", "ws://localhost:8484"},
			[]string{"other.example", "-"},
			[]string{"https://other.example", "http://localhost:8484"},
		},
		{
			"distinct services", "https://share.example",
			[]string{"https://share.example/a", "https://share.example?token=abc", "https://share.example:8443"},
			[]string{"https://share.example/a", "https://share.example?token=abc", "share.example:8443"},
			[]string{"https://share.example/a", "https://share.example?token=abc", "https://share.example:8443"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			capability := newLink(test.relays...)
			bare, key, err := capability.SplitURL(test.front)
			if err != nil {
				t.Fatal(err)
			}
			page, err := url.Parse(bare)
			if err != nil {
				t.Fatal(err)
			}
			if got := page.Query()["r"]; !slices.Equal(got, test.hints) {
				t.Fatalf("relay hints = %v, want %v", got, test.hints)
			}
			merged, err := link.Merge(bare, key)
			if err != nil || !slices.Equal(merged.Relays, test.want) {
				t.Fatalf("merged relays = %v, want %v, error=%v", merged.Relays, test.want, err)
			}
			if !slices.Equal(capability.Relays, test.relays) {
				t.Fatal("generating a link changed the relays for an alternate frontend")
			}
		})
	}
}

func TestTerminalOriginHintSurvivesKeyRemovalAndFrontendChange(t *testing.T) {
	const front = "https://share.example"
	for _, test := range []struct {
		name    string
		relays  []string
		aliases []string
		query   string
	}{
		{"after remote", []string{"https://other.example", front}, nil, "r=other.example&r=-"},
		{"with alias", []string{front}, []string{"jp1"}, "n=jp1&r=-"},
	} {
		t.Run(test.name, func(t *testing.T) {
			capability := newLink(test.relays...)
			capability.NodeAliases = test.aliases
			full, err := capability.URL(front)
			if err != nil {
				t.Fatal(err)
			}
			bare, key, err := capability.SplitURL(front)
			if err != nil {
				t.Fatal(err)
			}
			if bare != front+"/"+testShareID+"?"+test.query || full != bare+"#"+key {
				t.Fatalf("removing the fragment must produce the exact bare link: %s", bare)
			}
			splitBare, splitKey, err := link.Split(full)
			if err != nil || splitBare != bare || splitKey != key {
				t.Fatalf("Split and SplitURL disagree: %q vs %q, error=%v", splitBare, bare, err)
			}
			merged, err := link.Merge(bare, key)
			if err != nil || !reflect.DeepEqual(merged, capability) {
				t.Fatalf("merged relays=%v aliases=%v error=%v", merged.Relays, merged.NodeAliases, err)
			}
			alternate, err := merged.URL("https://backup.example")
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := link.Parse(alternate)
			if err != nil || !reflect.DeepEqual(reopened, capability) {
				t.Fatalf("alternate frontend changed relays=%v aliases=%v error=%v", reopened.Relays, reopened.NodeAliases, err)
			}
		})
	}
}

func TestOriginMarkerIsNotAResolvedRelay(t *testing.T) {
	if _, err := newLink("-").URL("https://share.example"); !errors.Is(err, link.ErrMalformedLink) {
		t.Fatalf("unresolved marker accepted as a sender endpoint: %v", err)
	}
}

func TestImplicitOriginInheritsOnlyFrontendPath(t *testing.T) {
	const front = "https://share.example"
	for _, suffix := range []string{"?", "?r=other.example#unused"} {
		bare, _, err := newLink(front).SplitURL(front + "/app" + suffix)
		if err != nil || bare != front+"/app/"+testShareID {
			t.Fatalf("frontend suffix %q leaked into bare link %q, error=%v", suffix, bare, err)
		}
	}
}

// Browsers convert a Unicode link host to its ASCII form before using the link
// origin as the implicit relay. The CLI must derive the same relay, or a link
// pasted from a chat that shows the Unicode spelling names an unreachable one.
func TestImplicitRelayResolvesUnicodeHostsLikeBrowser(t *testing.T) {
	for _, test := range []struct {
		host string
		want string
	}{
		{"münchen.de", "https://xn--mnchen-3ya.de"},
		{"MÜNCHEN.DE", "https://xn--mnchen-3ya.de"},
		{"文件.example:8443", "https://xn--5nqy36c.example:8443"},
		{"ex😀.com", "https://xn--ex-oo82a.com"},
		{"ＥＸＡＭＰＬＥ.com", "https://example.com"},
		{"ex。com", "https://ex.com"},
		{"xn--mnchen-3ya.de", "https://xn--mnchen-3ya.de"},
		{"straße.de", "https://xn--strae-oqa.de"},
		{"ü.com.", "https://xn--tda.com."},
		{"ü-.com", "https://xn----dha.com"},
		{"ü.com:8080", "https://xn--tda.com:8080"},
	} {
		t.Run(test.host, func(t *testing.T) {
			full := "https://" + test.host + "/" + testShareID + "#" + testKey
			got, err := link.Parse(full)
			if err != nil || !slices.Equal(got.Relays, []string{test.want}) {
				t.Fatalf("Parse relays=%v error=%v, want [%s]", got.Relays, err, test.want)
			}
			bare, key, err := link.Split(full)
			if err != nil {
				t.Fatal(err)
			}
			merged, err := link.Merge(bare, key)
			if err != nil || !reflect.DeepEqual(merged, got) {
				t.Fatalf("Merge(Split) = %+v, %v; want %+v", merged, err, got)
			}
		})
	}
}

func TestParseRejectsUnicodeHostsBrowsersRefuse(t *testing.T) {
	for _, host := range []string{
		"a\u200db.com", "\u2488.com", "\u00ad", "\u200b:8443", "xn--test.example",
		// Fullwidth look-alikes normalize to URL syntax characters, which a
		// browser refuses instead of reinterpreting as port/path/userinfo.
		"ü.com\uff1a8080", "ü.com\uff0fevil", "ü.com\uff20evil", "ü.com\uff1fx",
		"ü.com\uff03x", "ü.com\uff05x", "ü.com\uff3c", "ü\u3000.com",
		"[xn--bcher-kva.example]", "[bücher.example]:443", "[\uff11\uff12\uff17.\uff10.\uff10.\uff11]",
	} {
		full := "https://" + host + "/" + testShareID + "#" + testKey
		if _, err := link.Parse(full); !errors.Is(err, link.ErrMalformedLink) {
			t.Fatalf("Parse host %q error=%v, want ErrMalformedLink", host, err)
		}
		if _, _, err := link.Split(full); !errors.Is(err, link.ErrMalformedLink) {
			t.Fatalf("Split host %q error=%v, want ErrMalformedLink", host, err)
		}
		if _, err := link.Merge(full, testKey); !errors.Is(err, link.ErrMalformedLink) {
			t.Fatalf("Merge host %q error=%v, want ErrMalformedLink", host, err)
		}
		if _, err := newLink().URL("https://" + host); !errors.Is(err, link.ErrMalformedLink) {
			t.Fatalf("URL host %q error=%v, want ErrMalformedLink", host, err)
		}
	}
}

func TestUnicodeFrontendKeepsTheSameImplicitRelayAsItsASCIIForm(t *testing.T) {
	capability := newLink("https://xn--mnchen-3ya.de")
	for _, base := range []string{"https://münchen.de", "https://xn--mnchen-3ya.de"} {
		full, err := capability.URL(base)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(full, "?r=") {
			t.Fatalf("%s: relay hint was not elided for the frontend's own origin: %s", base, full)
		}
		parsed, err := link.Parse(full)
		if err != nil || !slices.Equal(parsed.Relays, capability.Relays) {
			t.Fatalf("%s: relays=%v error=%v", base, parsed.Relays, err)
		}
	}
}

// Browsers parse a link host whose last label is a number as IPv4: they rewrite
// shorthand to the dotted-quad origin and refuse any other numeric-ending host.
// The CLI must connect to the same implicit relay, not a spelling its own relay
// validation rejects as a host that ends in a number.
func TestImplicitRelayResolvesIPv4ShorthandLikeBrowser(t *testing.T) {
	for _, test := range []struct {
		host string
		want string
	}{
		{"127.1", "https://127.0.0.1"},
		{"127.1:8443", "https://127.0.0.1:8443"},
		{"0x7f.1", "https://127.0.0.1"},
		{"0X7F.0.0.1", "https://127.0.0.1"},
		{"2130706433", "https://127.0.0.1"},
		{"1.2.3", "https://1.2.0.3"},
		{"010.0.0.1", "https://8.0.0.1"},
		{"0x.1", "https://0.0.0.1"},
		{"0", "https://0.0.0.0"},
		{"4294967295", "https://255.255.255.255"},
		{"192.0.2.1.", "https://192.0.2.1"},
		{"0x00000000000000000000007f.000000000000000000001", "https://127.0.0.1"},
		{"\uff11\uff12\uff17.\uff11", "https://127.0.0.1"},
	} {
		t.Run(test.host, func(t *testing.T) {
			full := "https://" + test.host + "/" + testShareID + "#" + testKey
			got, err := link.Parse(full)
			if err != nil || !slices.Equal(got.Relays, []string{test.want}) {
				t.Fatalf("Parse relays=%v error=%v, want [%s]", got.Relays, err, test.want)
			}
			bare, key, err := link.Split(full)
			if err != nil {
				t.Fatal(err)
			}
			if want := test.want + "/" + testShareID; bare != want {
				t.Fatalf("Split bare = %q, want %q", bare, want)
			}
			merged, err := link.Merge(bare, key)
			if err != nil || !reflect.DeepEqual(merged, got) {
				t.Fatalf("Merge(Split) = %+v, %v; want %+v", merged, err, got)
			}
		})
	}
}

func TestOpaqueHostKeepsNumericSpellingWithExplicitRelay(t *testing.T) {
	for _, host := range []string{"127.1", "relay.123"} {
		bare := "custom://" + host + "/" + testShareID + "?r=relay.example"
		full := bare + "#" + testKey
		got, err := link.Parse(full)
		if err != nil || !slices.Equal(got.Relays, []string{"https://relay.example"}) {
			t.Errorf("Parse(%s) relays=%v error=%v", host, got.Relays, err)
		}
		if split, _, err := link.Split(full); err != nil || split != bare {
			t.Errorf("Split(%s) = %q, %v; want %q", host, split, err, bare)
		}
	}
}

func TestIPv4OriginHintPreservesOtherRelays(t *testing.T) {
	full := "http://127.1:8443/" + testShareID + "?r=-&r=relay.example#" + testKey
	got, err := link.Parse(full)
	want := []string{"http://127.0.0.1:8443", "https://relay.example"}
	if err != nil || !slices.Equal(got.Relays, want) {
		t.Fatalf("Parse relays=%v error=%v, want %v", got.Relays, err, want)
	}
}

func TestParseRejectsNumericHostsBrowsersRefuse(t *testing.T) {
	for _, host := range []string{
		"relay.123", "relay.0x1", "1.2.3.256", "1.2.3.4.5", "0x100000000", "4294967296",
		"256.0.0.1", "1.65536.1", "99999999999999999999999", "0x10000000000000000", "09.1", "0x1g.1", "1..2", ".1",
	} {
		t.Run(host, func(t *testing.T) {
			full := "https://" + host + "/" + testShareID + "#" + testKey
			if got, err := link.Parse(full); !errors.Is(err, link.ErrMalformedLink) {
				t.Fatalf("Parse(%q) relays=%v error=%v; want ErrMalformedLink", host, got.Relays, err)
			}
			if _, err := link.Merge("https://"+host+"/"+testShareID, testKey); !errors.Is(err, link.ErrMalformedLink) {
				t.Fatalf("Merge(%q) error = %v; want ErrMalformedLink", host, err)
			}
		})
	}
}
