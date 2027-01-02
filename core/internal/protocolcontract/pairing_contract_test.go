package protocolcontract

import (
	"errors"
	"testing"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/pairing"
)

func pairingCases(t *testing.T) []any {
	t.Helper()
	return []any{pairingCodes(t), pairingEndpoints(t), pairingContexts(t), pickupRoutes(t)}
}

func pairingCodes(t *testing.T) any {
	t.Helper()
	inputs := []string{
		"042193605", "042 193 605", "042-193-605", " 042 193-605 ",
		"000000000", "999999999", "001 000 002",
	}
	accepted := make([]any, 0, len(inputs))
	for _, raw := range inputs {
		code, err := pairing.ParseCode(raw)
		if err != nil {
			t.Fatal(err)
		}
		accepted = append(accepted, map[string]string{
			"raw": raw, "slot": code.Slot().Digits(), "secret": code.Secret().Digits(),
			"digits": code.Digits(), "display": code.Display(),
		})
	}
	rejected := []string{
		"", " - ", "42193605", "0042193605", "04219360a", "042_193_605",
		"０４２１９３６０５", "042\t193605", "042193605\n", "042\u00a0193605",
		"042\u200b193605", "042–193–605", "042193605\x00", "https://example.org/p#042193605",
	}
	for _, raw := range rejected {
		if _, err := pairing.ParseCode(raw); !errors.Is(err, pairing.ErrInvalidCode) {
			t.Fatalf("expected invalid pairing code for %q", raw)
		}
	}
	return map[string]any{"name": "codes", "accepted": accepted, "rejected": rejected}
}

func pairingEndpoints(t *testing.T) any {
	t.Helper()
	inputs := []string{
		"HTTPS://API.Example.org:0443/v1/pairing/", "wss://api.example.org/v1/pairing",
		"https://example.org", "https://example.org/",
		"https://example.org:8443/Team/%76%32/pairing", "https://例子.测试/取件%20码",
		"https://example.org/%e5%8f%96%e4%bb%b6/%7e!()*'[]", "https://[2001:0db8::1]:443/pair",
		"https://example.org/Team%3bwest/%40pair", "https://example.org/Team;west/@pair",
		"https://example.org/取%3b件/^|{}",
		"http://localhost:80/dev", "ws://127.0.0.2:8080/pairing", "ws://[::1]/",
		"http://[::ffff:127.0.0.1]/v2/pairing",
	}
	accepted := make([]any, 0, len(inputs))
	for _, raw := range inputs {
		endpoint, err := networkendpoint.NormalizePairing(raw)
		if err != nil {
			t.Fatalf("pairing endpoint %q: %v", raw, err)
		}
		if canonical, err := networkendpoint.NormalizePairing(endpoint.BaseURL); err != nil || canonical != endpoint {
			t.Fatalf("unstable pairing identity for %q", raw)
		}
		accepted = append(accepted, map[string]string{
			"raw": raw, "baseURL": endpoint.BaseURL, "senderURL": endpoint.SenderURL, "joinURL": endpoint.JoinURL,
		})
	}
	rejected := []string{
		"", "/v2/pairing", "https:///pair", "ftp://example.org", "http://example.org",
		"ws://127.example.org", "ws://127.1", "ws://[::2]", "ws://localhost.example.org",
		"https://user:pass@example.org", "https://@example.org", "https://example.org:",
		"https://example.org:0", "https://example.org:65536", "https://%65xample.org",
		"https://example.org/?", "https://example.org/pair?route=west", "https://example.org/#",
		"https://example.org/pair#fragment", " https://example.org", "https://example.org/a b",
		"https://example.org//", "https://example.org/a//b", "https://example.org/a/./b",
		"https://example.org/a/%2e./b", "https://example.org/a%2fb", "https://example.org/取%2F件",
		"https://example.org/a%5Cb", "https://example.org/a\\b", "https://example.org/%252e",
		"https://example.org/%3f", "https://example.org/%23", "https://example.org/%00",
		"https://example.org/%FF", "https://example.org/%c2%85", "https://example.org/%",
	}
	for _, raw := range rejected {
		if _, err := networkendpoint.NormalizePairing(raw); !errors.Is(err, networkendpoint.ErrInvalid) {
			t.Fatalf("expected invalid pairing service for %q", raw)
		}
	}
	return map[string]any{"name": "endpoints", "accepted": accepted, "rejected": rejected}
}

func pairingContexts(t *testing.T) any {
	t.Helper()
	inputs := []struct{ service, slot string }{
		{"HTTPS://API.Example.org:0443/v1/pairing/", "042"},
		{"wss://api.example.org/v1/pairing", "042"},
		{"https://api.example.org/v1/pairing", "043"},
		{"https://api.example.org/team/v1/pairing", "042"},
		{"https://例子.测试:8443/取件%20码", "000"},
		{"ws://[::1]:80/dev/", "999"},
	}
	bindings := make([]any, 0, len(inputs))
	for _, input := range inputs {
		slot, err := pairing.ParseSlot(input.slot)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := pairing.NewContext(input.service, slot)
		if err != nil {
			t.Fatal(err)
		}
		bindings = append(bindings, map[string]string{
			"service": input.service, "slot": input.slot, "baseURL": ctx.Endpoint().BaseURL,
			"wSalt": b64(ctx.WSalt()), "confirmationAAD": b64(ctx.ConfirmationAAD()),
		})
	}
	return map[string]any{
		"name": "contexts", "identityA": pairing.ReceiverIdentity, "identityB": pairing.SenderIdentity,
		"bindings": bindings,
	}
}
