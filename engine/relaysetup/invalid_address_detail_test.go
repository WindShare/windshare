package relaysetup

import (
	"errors"
	"net/http"
	"testing"

	"github.com/windshare/windshare/engine/relayconfig"
)

// Relay setup must explain a malformed relay address with the same detail as
// share --relay and relay enable/disable/remove, and mark it as a usage error.
func TestSetupReportsMalformedRelayAddressDetail(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		entered string
		want    string
	}{
		{name: "host and port", entered: "127.0.0.1:8484", want: "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"},
		{name: "bare host", entered: "relay.example", want: "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"},
		{name: "unsupported scheme", entered: "ftp://relay.example", want: "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"},
		{name: "port out of range", entered: "https://relay.example:99999", want: "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"},
		{name: "fragment", entered: "https://relay.example#f", want: "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"},
		{name: "trailing space", entered: "https://relay.example ", want: "invalid relay URL: contains whitespace or invisible spacing; remove it from the address"},
		{name: "numeric host", entered: "https://relay.0", want: `invalid relay URL: host "relay.0" ends in a number; use a DNS name or a canonical IP address`},
	} {
		for _, operation := range []Operation{AddProfile, AuthorizeDevice} {
			t.Run(test.name+"/"+string(operation), func(t *testing.T) {
				t.Parallel()
				service := New(Dependencies{
					Store: &memoryStore{},
					HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
						t.Errorf("unexpected network discovery request for %q: %s", test.entered, req.URL)
						return nil, errors.New("unexpected request")
					}),
				})
				_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: operation, Anonymous: operation == AddProfile}, nil)
				if err == nil || err.Error() != test.want {
					t.Fatalf("error = %v, want %q", err, test.want)
				}
				if !errors.Is(err, relayconfig.ErrRelayURL) || !relayconfig.IsUsageError(err) {
					t.Fatalf("error %v is not classified as an invalid relay URL usage error", err)
				}
			})
		}
	}
}

// A valid relay endpoint that is not a discovery base URL keeps the
// discovery-specific rejection.
func TestSetupKeepsDiscoveryBaseURLRejectionForQuery(t *testing.T) {
	t.Parallel()
	service := New(Dependencies{
		Store: &memoryStore{},
		HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
			t.Errorf("unexpected network discovery request: %s", req.URL)
			return nil, errors.New("unexpected request")
		}),
	})
	_, err := service.Run(t.Context(), Request{URL: "https://relay.example?x=1", Operation: AddProfile, Anonymous: true}, nil)
	if err == nil || err.Error() != "relay discovery requires an HTTP(S) base URL" {
		t.Fatalf("error = %v, want discovery base URL rejection", err)
	}
}
