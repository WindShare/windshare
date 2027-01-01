package protocolcontract

import (
	"encoding/binary"
	"slices"
	"strconv"
	"testing"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/networkendpoint"
)

func capabilityLinkCases(t *testing.T, f *fixture) []any {
	t.Helper()
	var cases []any
	for _, test := range []struct {
		name    string
		front   string
		relays  []string
		aliases []string
	}{
		{"implicit-origin", "https://share.example/app", nil, nil},
		{"same-origin-websocket", "https://share.example", []string{"wss://share.example"}, nil},
		{"alternate-frontend", "https://backup.example/mount", []string{"wss://share.example"}, nil},
		{"default-port", "https://SHARE.example:443/app", []string{"wss://share.example:0443/"}, nil},
		{"local-port", "http://localhost:8484/app", []string{"ws://localhost:8484"}, nil},
		{"ipv6", "http://[::1]:8484", []string{"ws://[::1]:8484"}, nil},
		{"other-origin", "https://share.example", []string{"wss://relay.example"}, nil},
		{"relay-subpath", "https://share.example/app", []string{"wss://share.example/app"}, nil},
		{"relay-query", "https://share.example", []string{"wss://share.example?token=abc"}, nil},
		{"multiple-relays", "https://share.example", []string{"wss://share.example", "wss://relay.example"}, nil},
		{"origin-after-remote", "http://localhost:8484/app", []string{"https://relay.example", "ws://localhost:8484"}, nil},
		{"directory-only", "https://share.example", nil, []string{"jp1", "sg1"}},
		{"mixed-routes", "https://share.example/app", []string{
			"https://文件.example:8443/é|%2Fteam^/?token=a%2fb+~&flag&token=x;share_id=other",
			"wss://share.example",
		}, []string{"sg1", "jp1"}},
	} {
		capability, err := link.NewSenderAuthenticated(f.readSecret, f.edPublic, test.relays)
		if err != nil {
			t.Fatal(err)
		}
		capability.NodeAliases = test.aliases
		full, err := capability.URL(test.front)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := link.Parse(full)
		if err != nil {
			t.Fatal(err)
		}
		// Published capabilities already have explicit routes. An implicit URL
		// needs its original page exactly once, before handoff to another host.
		if len(test.relays)+len(test.aliases) == 0 {
			capability = parsed
		}
		wire, err := capability.EncodePortable()
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		dials := dialURLs(t, parsed.Relays)
		delivered, err := link.DecodePortable(wire)
		if err != nil || !slices.Equal(delivered.NodeAliases, parsed.NodeAliases) ||
			!slices.Equal(dialURLs(t, delivered.Relays), dials) {
			t.Fatalf("%s: portable and URL routes disagree: %v", test.name, err)
		}
		cases = append(cases, map[string]any{
			"name": test.name, "url": full, "relays": append([]string{}, parsed.Relays...),
			"nodeAliases": append([]string{}, parsed.NodeAliases...), "portableB64": b64(wire), "dialEndpoints": dials,
		})
	}
	return cases
}

func dialURLs(t *testing.T, bases []string) []string {
	t.Helper()
	urls := make([]string, 0, len(bases))
	for _, base := range bases {
		relay, err := networkendpoint.NormalizeRelay(base)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, relay.DialURL)
	}
	return urls
}

func rejectedPortableCases(t *testing.T, f *fixture) []any {
	t.Helper()
	// Build invalid deliveries independently of the production encoder.
	header := slices.Concat([]byte{1, suite}, f.readSecret, f.pkHash, f.shareIDRaw)
	var cases []any
	for _, test := range []struct {
		name            string
		relays, aliases []string
	}{
		{"missing-route", nil, nil},
		{"origin-marker", []string{"-"}, nil},
		{"hostname-shorthand", []string{"relay.example"}, nil},
		{"reserved-query", []string{"https://relay.example?%73hare_id=x"}, nil},
		{"invalid-second-relay", []string{"https://relay.example", "https://other.example/%2E."}, nil},
		{"userinfo", []string{"https://user:password@relay.example"}, nil},
		{"fragment", []string{"https://relay.example/#key"}, nil},
		{"invalid-utf8", []string{"https://relay.example/\xff"}, nil},
		{"leading-bom", []string{"\ufeffhttps://relay.example"}, nil},
		{"unescaped-path", []string{"https://relay.example/a|b"}, nil},
		{"invalid-alias", nil, []string{"JP1"}},
		{"duplicate-alias", nil, []string{"jp1", "jp1"}},
		{"combined-count", []string{"https://relay.example"}, []string{"a", "b", "c", "d", "e", "f", "g", "h"}},
	} {
		wire := slices.Concat(header, []byte{byte(len(test.relays)), byte(len(test.aliases))})
		for _, hint := range slices.Concat(test.relays, test.aliases) {
			wire = binary.BigEndian.AppendUint16(wire, uint16(len(hint)))
			wire = append(wire, hint...)
		}
		if _, err := link.DecodePortable(wire); err == nil {
			t.Fatalf("accepted %s", test.name)
		}
		cases = append(cases, map[string]any{"name": test.name, "portableB64": b64(wire)})
	}
	return cases
}

// Copied capabilities reach the CLI and the browser through the same clipboard.
// Both runtimes must accept and reject each spelling identically.
func copiedCapabilityLinkCases(t *testing.T, f *fixture) []any {
	t.Helper()
	capability, err := link.NewSenderAuthenticated(f.readSecret, f.edPublic, nil)
	if err != nil {
		t.Fatal(err)
	}
	bare, key, err := capability.SplitURL("https://share.example/app")
	if err != nil {
		t.Fatal(err)
	}
	full := bare + "#" + key
	encodedKey := "%" + strconv.FormatInt(int64(key[0]), 16) + key[1:]
	var cases []any
	for _, test := range []struct{ name, url string }{
		{"c0-control-boundaries", "\x00" + full + "\x1f"},
		{"wrapped-route", bare[:len(bare)-4] + "\r\n" + bare[len(bare)-4:] + "#" + key},
		{"wrapped-key", bare + "#" + key[:22] + "\n" + key[22:]},
		{"origin-with-alias", bare + "?n=jp1&r=-#" + key},
		{"single-dot-segment", bare + "/.#" + key},
		{"encoded-single-dot-segment", bare + "/%2E/#" + key},
		{"double-dot-segment", bare + "/x/.%2e#" + key},
		{"double-dot-removes-route", bare + "/..#" + key},
		{"encoded-slash-after-route", bare + "%2F#" + key},
		{"repeated-fragment-delimiter", bare + "##" + key},
		{"url-inside-fragment", bare + "#https://other.example/#" + key},
		{"percent-encoded-key", bare + "#" + encodedKey},
		{"space-prefixed-key", bare + "# " + key},
		{"two-links-joined-by-newline", full + "\nhttps://other.example/" + bare[len(bare)-16:] + "#" + key},
	} {
		parsed, err := link.Parse(test.url)
		result := map[string]any{"name": test.name, "url": test.url, "accepted": err == nil}
		if err == nil {
			result["relays"] = parsed.Relays
			if len(parsed.NodeAliases) > 0 {
				result["nodeAliases"] = parsed.NodeAliases
			}
		}
		cases = append(cases, result)
	}
	return cases
}
