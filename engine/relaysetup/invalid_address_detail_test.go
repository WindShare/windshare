package relaysetup

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

// Relay setup must explain malformed discovery URLs before contacting any
// relay, preserving base-URL diagnostics under ErrRelayURL regardless of query
// text and classifying valid bases with queries under ErrDiscoveryQuery.
func TestSetupReportsMalformedDiscoveryAddressDetail(t *testing.T) {
	t.Parallel()
	const (
		wantFormat      = "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"
		wantWhitespace  = "invalid relay URL: contains whitespace or invisible spacing; remove it from the address"
		wantEmptyPort   = `invalid relay URL: port cannot be empty; remove the trailing ":" or specify a port`
		wantInvalidPort = "invalid relay URL: port must be between 1 and 65535"
		wantQuery       = "relay discovery does not accept query parameters; use the relay base URL"
	)
	for _, test := range []struct {
		name           string
		entered        string
		want           string
		discoveryQuery bool
	}{
		{name: "host and port", entered: "127.0.0.1:8484", want: wantFormat},
		{name: "unsupported scheme", entered: "ftp://relay.example", want: wantFormat},
		{name: "fragment before query", entered: "https://relay.example#a?b", want: wantFormat},
		{name: "empty port", entered: "https://relay.example:", want: wantEmptyPort},
		{name: "empty port with query", entered: "https://relay.example:?x=1", want: wantEmptyPort},
		{name: "empty port with backslash in query", entered: `https://relay.example:?x=a\b`, want: wantEmptyPort},
		{name: "zero port", entered: "https://relay.example:0", want: wantInvalidPort},
		{name: "out-of-range port", entered: "https://relay.example:65536", want: wantInvalidPort},
		{name: "out-of-range port with query", entered: "https://relay.example:65536?x=1", want: wantInvalidPort},
		{name: "numeric host with backslash in query", entered: `https://relay.0?x=a\b`, want: `invalid relay URL: host "relay.0" ends in a number; use a DNS name or a canonical IP address`},
		{name: "base path space with query", entered: "https://relay.example/my team?x=1", want: wantWhitespace},
		{name: "query parameter", entered: "https://relay.example?x=1", want: wantQuery, discoveryQuery: true},
		{name: "reserved share_id query", entered: "https://relay.example?share_id=1", want: wantQuery, discoveryQuery: true},
		{name: "bare trailing question mark", entered: "https://relay.example?", want: wantQuery, discoveryQuery: true},
		{name: "query with space", entered: "https://relay.example?note=hello world", want: wantQuery, discoveryQuery: true},
		{name: "query with backslash", entered: `https://relay.example?x=a\b`, want: wantQuery, discoveryQuery: true},
		{name: "query with fragment", entered: "https://relay.example?x=1#f", want: wantQuery, discoveryQuery: true},
	} {
		for _, operation := range []Operation{AddProfile, AuthorizeDevice} {
			t.Run(test.name+"/"+string(operation), func(t *testing.T) {
				t.Parallel()
				service := New(Dependencies{
					Store: &memoryStore{},
					Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
						t.Errorf("unexpected network discovery request for %q: %s", test.entered, req.URL)
						return nil, errors.New("unexpected request")
					}),
				})
				_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: operation, Anonymous: operation == AddProfile}, nil)
				if err == nil || err.Error() != test.want {
					t.Fatalf("error = %v, want %q", err, test.want)
				}
				if test.discoveryQuery {
					if !errors.Is(err, ErrDiscoveryQuery) || !IsUsageError(err) || errors.Is(err, relayconfig.ErrRelayURL) || relayconfig.IsUsageError(err) {
						t.Fatalf("discovery query error %v should match ErrDiscoveryQuery and IsUsageError outside relayconfig.ErrRelayURL", err)
					}
					return
				}
				if !errors.Is(err, relayconfig.ErrRelayURL) || !IsUsageError(err) || !relayconfig.IsUsageError(err) {
					t.Fatalf("error %v is not classified as an invalid relay URL usage error", err)
				}
				if diag, ok := relayconfig.ValidationDiagnostic(err); !ok || diag != test.want || relayconfig.SafeValidationMessage(err) != test.want {
					t.Fatalf("relay URL error %v lost diagnostic contract: diag=%q ok=%v safe=%q", err, diag, ok, relayconfig.SafeValidationMessage(err))
				}
			})
		}
	}
}

// A remote relay returning a malformed relay_url (such as an empty port or
// unescaped path whitespace) must fail discovery as a server identity mismatch
// rather than slipping past sameRelay and surfacing as a user usage error.
func TestDiscoveryRejectsMalformedRemoteRelayURLAsServerMismatch(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		entered    string
		advertised string
	}{
		{name: "empty trailing-colon port", entered: "https://relay.example", advertised: "https://relay.example:"},
		{name: "unescaped space in path", entered: "https://relay.example/my%20team", advertised: "https://relay.example/my team"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &memoryStore{}
			service := New(Dependencies{
				Store: store,
				Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
					return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": test.advertised})
				}),
			})
			_, err := service.Run(t.Context(), Request{URL: test.entered, Operation: AddProfile, Anonymous: true}, nil)
			if err == nil || err.Error() != relayIdentityMismatchMessage {
				t.Fatalf("error = %v, want %q", err, relayIdentityMismatchMessage)
			}
			if errors.Is(err, relayconfig.ErrRelayURL) || IsUsageError(err) {
				t.Fatalf("server discovery mismatch was misclassified as user error: %v", err)
			}
			if len(store.saved.Profiles) != 0 {
				t.Fatalf("malformed remote relay_url was saved: %+v", store.saved.Profiles)
			}
		})
	}
}

// Malformed URLs must fail as usage errors before matching or reaping a saved
// pending setup, while manual access-key installation keeps routing queries and
// enforces shared relay URL rules directly.
func TestSetupValidatesAddressBeforePendingStateAndKeepsManualKeyQueries(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0)
	for _, test := range []struct {
		name    string
		pending *PendingSetup
	}{
		{name: "active pending", pending: func() *PendingSetup {
			p := expiredPending(now)
			setExpiry(p, now.Add(time.Minute).UnixMilli())
			return p
		}()},
		{name: "expired pending", pending: expiredPending(now)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			saved := prior()
			saved.seedPairing(test.pending)
			store := &memoryStore{saved: saved}
			service := New(Dependencies{
				Store: store,
				Now:   func() time.Time { return now },
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					t.Errorf("unexpected network request %s", req.URL)
					return nil, errors.New("unexpected request")
				}),
			})
			for _, tc := range []struct {
				req  Request
				want error
			}{
				{Request{URL: "127.0.0.1:8484", Operation: AddProfile}, relayconfig.ErrRelayURL},
				{Request{URL: "https://relay.example?x=1", Operation: AddProfile, Anonymous: true}, ErrDiscoveryQuery},
				{Request{URL: "127.0.0.1:8484", AccessKey: "manual-key", Operation: AddProfile}, relayconfig.ErrRelayURL},
				{Request{URL: "https://relay.example:", AccessKey: "manual-key", Operation: AddProfile}, relayconfig.ErrRelayURL},
				{Request{URL: "https://relay.example:65536", AccessKey: "manual-key", Operation: AddProfile}, relayconfig.ErrRelayURL},
				{Request{URL: "https://relay.example/my team", AccessKey: "manual-key", Operation: AddProfile}, relayconfig.ErrRelayURL},
				{Request{URL: "https://relay.example?share_id=1", AccessKey: "manual-key", Operation: AddProfile}, relayconfig.ErrRelayURL},
			} {
				_, err := service.Run(t.Context(), tc.req, nil)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrPendingSetup) {
					t.Fatalf("Run(%+v) = %v, want %v without ErrPendingSetup", tc.req, err, tc.want)
				}
				if store.saved.onlyPairing() == nil || store.saved.onlyPairing().OperationID != test.pending.OperationID {
					t.Fatalf("invalid request %+v mutated pending setup: %+v", tc.req, store.saved.onlyPairing())
				}
			}
		})
	}

	store := &memoryStore{saved: prior()}
	service := New(Dependencies{
		Store: store,
		Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
			t.Errorf("manual key with routing query should skip network discovery: %s", req.URL)
			return nil, errors.New("unexpected request")
		}),
	})
	result, err := service.Run(t.Context(), Request{
		URL: "https://relay.example?route=eu", AccessKey: "manual-key", Operation: AddProfile,
	}, nil)
	if err != nil || result.RelayURL != "https://relay.example?route=eu" {
		t.Fatalf("manual key with routing query = (%+v, %v)", result, err)
	}
	if _, err := service.Run(t.Context(), Request{
		URL: "https://relay.example?share_id=1", AccessKey: "manual-key", Operation: AddProfile,
	}, nil); !errors.Is(err, relayconfig.ErrRelayURL) || !errors.Is(err, relayconfig.ErrReservedRelayQuery) {
		t.Fatalf("manual key with reserved share_id = %v, want ErrReservedRelayQuery", err)
	}
	if _, err := service.Run(t.Context(), Request{
		URL: "https://relay.example/my team", AccessKey: "manual-key", Operation: AddProfile,
	}, nil); !errors.Is(err, relayconfig.ErrRelayURL) {
		t.Fatalf("manual key with path space = %v, want ErrRelayURL", err)
	}
	if _, err := service.Run(t.Context(), Request{
		URL: "https://relay.example:", AccessKey: "manual-key", Operation: AddProfile,
	}, nil); !errors.Is(err, relayconfig.ErrRelayURL) {
		t.Fatalf("manual key with empty port = %v, want ErrRelayURL", err)
	} else if desc, ok := relayconfig.DescribeError(err); !ok || desc.Detail().Reason != relayconfig.ReasonRelayEmptyPort {
		t.Fatalf("manual key empty port DescribeError = (%+v, %v), want %q", desc, ok, relayconfig.ReasonRelayEmptyPort)
	}
	if _, err := service.Run(t.Context(), Request{
		URL: "https://relay.example:65536", AccessKey: "manual-key", Operation: AddProfile,
	}, nil); !errors.Is(err, relayconfig.ErrRelayURL) {
		t.Fatalf("manual key with out-of-range port = %v, want ErrRelayURL", err)
	} else if desc, ok := relayconfig.DescribeError(err); !ok || desc.Detail().Reason != relayconfig.ReasonRelayInvalidPort {
		t.Fatalf("manual key out-of-range port DescribeError = (%+v, %v), want %q", desc, ok, relayconfig.ReasonRelayInvalidPort)
	}
}

func TestDiscoveryUsesCanonicalOriginAndClassifiesRequestUsageErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entered    string
		wantTarget string
	}{
		{"https://m\u00fcnchen.de/team", "https://xn--mnchen-3ya.de/.well-known/windshare"},
		{"https://ex\u3002com", "https://ex.com/.well-known/windshare"},
		{"wss://RELAY.EXAMPLE:443/team", "https://relay.example/.well-known/windshare"},
		{"ws://127.0.0.1:80/team", "http://127.0.0.1/.well-known/windshare"},
	} {
		t.Run(tc.entered, func(t *testing.T) {
			t.Parallel()
			var gotURL string
			service := New(Dependencies{
				Store: &memoryStore{},
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					gotURL = req.URL.String()
					return response(http.StatusOK, map[string]any{"version": 1, "access": "open", "relay_url": tc.entered})
				}),
			})
			if _, err := service.Run(t.Context(), Request{URL: tc.entered, Operation: AddProfile, Anonymous: true}, nil); err != nil {
				t.Fatalf("Run(%q) = %v", tc.entered, err)
			}
			if gotURL != tc.wantTarget {
				t.Fatalf("discovery request URL = %q, want %q", gotURL, tc.wantTarget)
			}
		})
	}

	service := New(Dependencies{Store: &memoryStore{}})
	for _, req := range []Request{
		{URL: "https://relay.example", Operation: Operation("bogus")},
		{URL: "https://relay.example", Operation: AddProfile, Anonymous: true, AccessKey: "secret"},
		{URL: "https://relay.example", Operation: AuthorizeDevice, Anonymous: true},
	} {
		if _, err := service.Run(t.Context(), req, nil); err == nil || !IsUsageError(err) {
			t.Fatalf("Run(%+v) = %v, want IsUsageError", req, err)
		}
	}
	if !IsUsageError(ErrInvalidDeviceName) || IsUsageError(ErrPendingSetup) {
		t.Fatal("IsUsageError misclassified setup sentinels")
	}
}
