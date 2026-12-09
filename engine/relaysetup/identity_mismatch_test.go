package relaysetup

import (
	"net/http"
	"strings"
	"testing"
)

func TestRelayIdentityMismatchNamesAdvertisedRelayURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		entered    string
		advertised string
		want       string
	}{
		{
			name:       "host alias",
			entered:    "http://localhost:8787",
			advertised: "http://127.0.0.1:8787",
			want:       `relay discovery returned a different relay identity; the relay advertises relay_url "http://127.0.0.1:8787"`,
		},
		{
			name:       "different mount",
			entered:    "https://relay.example/team",
			advertised: "https://relay.example",
			want:       `relay discovery returned a different relay identity; the relay advertises relay_url "https://relay.example"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &memoryStore{}
			service := New(Dependencies{Store: store, HTTP: fakeHTTP(func(*http.Request) (*http.Response, error) {
				return response(200, map[string]any{"version": 1, "access": "open", "relay_url": test.advertised})
			})})
			_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: AddProfile, Anonymous: true}, nil)
			if err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if len(store.saved.Profiles) != 0 {
				t.Fatalf("mismatched relay was saved: %+v", store.saved.Profiles)
			}
		})
	}
}

func TestRelayIdentityMismatchOmitsUnusableAdvertisedURL(t *testing.T) {
	t.Parallel()
	const want = "relay discovery returned a different relay identity"
	for _, advertised := range []string{"", "not a url", "ftp://relay.example", "https://relay.example/\nforged"} {
		if got := relayIdentityMismatch(advertised).Error(); got != want {
			t.Errorf("advertised %q: error = %q, want %q", advertised, got, want)
		}
	}
	if got := relayIdentityMismatch("https://relay.example").Error(); !strings.HasSuffix(got, `the relay advertises relay_url "https://relay.example"`) {
		t.Errorf("valid advertised URL missing from %q", got)
	}
}
