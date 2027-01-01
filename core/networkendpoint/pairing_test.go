package networkendpoint

import (
	"errors"
	"strings"
	"testing"
)

func TestPairingIdentitiesKeepDistinctRoutes(t *testing.T) {
	for _, mount := range []string{"/Team;west", "/Team%3Bwest", "/team;west", "/team%3Bwest"} {
		const origin = "https://example.org"
		endpoint, err := NormalizePairing(origin + mount)
		if err != nil || endpoint.BaseURL != origin+mount {
			t.Errorf("lost route %q: %+v, %v", mount, endpoint, err)
		}
	}
}

func TestPairingMountAndRelayRemainIndependent(t *testing.T) {
	const raw = "HTTPS://Example.org:443/Team/%76%32/pairing/"
	got, err := NormalizePairing(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := Pairing{
		BaseURL:   "https://example.org/Team/v2/pairing",
		SenderURL: "wss://example.org/Team/v2/pairing/sender",
		JoinURL:   "wss://example.org/Team/v2/pairing/join",
	}
	if got != want {
		t.Fatalf("pairing endpoint = %+v, want %+v", got, want)
	}
	const query = "?route=private-tenant"
	relay, err := NormalizeRelay(raw + query)
	if err != nil || relay.IdentityURL != "wss://example.org/Team/%76%32/pairing/v2/ws" ||
		relay.DialURL != relay.IdentityURL+query {
		t.Fatalf("relay identity or routing changed: %+v, %v", relay, err)
	}
	if _, err := NormalizePairing(raw + query); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "private-tenant") {
		t.Fatal("pairing accepted or disclosed a relay query")
	}
}
