package urlhost_test

import (
	"errors"
	"net/url"
	"testing"

	"github.com/windshare/windshare/core/urlhost"
)

func TestNormalizePreservesURLComponentsAndIsIdempotent(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"https://relay.example:8443/a%2Fb?token=a%2fb+~&flag", "https://relay.example:8443/a%2Fb?token=a%2fb+~&flag"},
		{"https://münchen.de:8443/a%2Fb?token=a%2fb+~&flag", "https://xn--mnchen-3ya.de:8443/a%2Fb?token=a%2fb+~&flag"},
		{"https://xn--mnchen-3ya.de/path#key", "https://xn--mnchen-3ya.de/path#key"},
		{"https://XN--MNCHEN-3YA.de/path", "https://xn--mnchen-3ya.de/path"},
		{"http://[::1]:8080/a", "http://[::1]:8080/a"},
		{"https://ＥＸＡＭＰＬＥ.com", "https://example.com"},
	} {
		t.Run(test.input, func(t *testing.T) {
			parsed, err := url.Parse(test.input)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := urlhost.Normalize(parsed); err != nil {
					t.Fatal(err)
				}
				if got := parsed.String(); got != test.want {
					t.Fatalf("normalized = %q, want %q", got, test.want)
				}
			}
		})
	}
}

func TestNormalizeBrowserHostPreservesURLComponents(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"https://１２７．１:8443/p%2Fq?r=-#key", "https://127.0.0.1:8443/p%2Fq?r=-#key"},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http://127.0.0.1:", "http://127.0.0.1"},
		{"ws://0177.1", "ws://127.0.0.1"},
		{"wss://0x7f.1", "wss://127.0.0.1"},
		{"ftp://127.1", "ftp://127.0.0.1"},
		{"file://127.1/path", "file://127.0.0.1/path"},
		{"custom://relay.123", "custom://relay.123"},
		{"custom://127.1:8080", "custom://127.1:8080"},
		{"https://[::ffff:127.0.0.1]", "https://[::ffff:127.0.0.1]"},
	} {
		u, err := url.Parse(test.input)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := urlhost.NormalizeBrowserHost(u); err != nil || u.String() != test.want {
				t.Fatalf("NormalizeBrowserHost(%q) = %q, %v; want %q", test.input, u, err, test.want)
			}
		}
	}
}

func TestNormalizeBrowserHostDoesNotCommitInvalidIDNAMapping(t *testing.T) {
	u := url.URL{Scheme: "https", Host: "relay.１２３:8443"}
	before := u
	if err := urlhost.NormalizeBrowserHost(&u); !errors.Is(err, urlhost.ErrInvalidHost) || u != before {
		t.Fatalf("invalid numeric host: URL=%v, err=%v", u, err)
	}
}

func TestNormalizeRejectsErasedDomainsAndInvalidALabels(t *testing.T) {
	for _, host := range []string{
		"", "\u00ad", "\u200b:8443", "xn--.com", "b\u00fccher.xn--.example", "b\u00fccher.xn--abc-.example",
		"xn--test.example", "a.xn--a.com", "ü.com：8080", "a\u200db.com",
		"[xn--bcher-kva.example]", "[XN--BCHER-KVA.example]:443", "[a.xn--bcher-kva.example]",
		"[bücher.example]", "[bücher.example]:443", "[\uff11\uff12\uff17.\uff10.\uff10.\uff11]",
		"[\uff25\uff38\uff21\uff2d\uff30\uff2c\uff25.com]", "\uff3bbücher.example\uff3d",
	} {
		t.Run(host, func(t *testing.T) {
			parsed := &url.URL{Scheme: "https", Host: host, RawQuery: "token=a%2fb"}
			before := *parsed
			if err := urlhost.Normalize(parsed); err == nil {
				t.Fatal("invalid host accepted")
			}
			if *parsed != before {
				t.Fatal("failed normalization mutated URL")
			}
		})
	}
	for _, host := range []string{"[xn--bcher-kva.example]", "[bücher.example]:443", "[\uff11\uff12\uff17.\uff10.\uff10.\uff11]"} {
		parsed := &url.URL{Scheme: "https", Host: host}
		if err := urlhost.Normalize(parsed); !errors.Is(err, urlhost.ErrInvalidHost) {
			t.Fatalf("Normalize(%q) err = %v, want ErrInvalidHost", host, err)
		}
	}
	// Bracketed ASCII hosts stay bracketed so downstream IPv6 checks still see them.
	parsed := &url.URL{Scheme: "https", Host: "[ws.example]:443"}
	if err := urlhost.Normalize(parsed); err != nil || parsed.Host != "[ws.example]:443" {
		t.Fatalf("Normalize([ws.example]:443) = (%q, %v), want unchanged host", parsed.Host, err)
	}
}

func TestEndsInNumberMatchesWHATWGRule(t *testing.T) {
	for _, host := range []string{
		"127.1", "127.1.", "2130706433", "192.0.2.1", "192.0.2.1.", "192.0.2.256",
		"0177.0.0.1", "127.0.0.01", "0x7f.0.0.1", "0x7f000001", "0x", "0X", "0x.",
		"relay.123", "relay.123.", "relay.08", "relay.0x10", "relay.0X1f", "relay.0x",
	} {
		if !urlhost.EndsInNumber(host) {
			t.Errorf("EndsInNumber(%q) = false, want true", host)
		}
	}
	for _, host := range []string{
		"", ".", "..", "192.0.2.1..", "ws.example", "ws.example.", "my_host.local",
		"localhost", "123.example", "relay123", "relay.0x1g", "relay.x10", "0xg", "relay.1e3", "relay.0x0x1",
	} {
		if urlhost.EndsInNumber(host) {
			t.Errorf("EndsInNumber(%q) = true, want false", host)
		}
	}
}
