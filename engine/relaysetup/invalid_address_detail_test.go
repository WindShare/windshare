package relaysetup

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

// Relay setup must explain malformed relay and discovery URLs with consistent
// ErrRelayURL usage diagnostics before contacting any relay.
func TestSetupReportsMalformedRelayAddressDetail(t *testing.T) {
	t.Parallel()
	const (
		wantFormat     = "invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL with a host and no user:password@ or #fragment"
		wantWhitespace = "invalid relay URL: contains whitespace or invisible spacing; remove it from the address"
		wantEmptyPort  = `invalid relay URL: port cannot be empty; remove the trailing ":" or specify a port`
		wantQuery      = "invalid relay URL: relay discovery does not accept query parameters; use the relay base URL"
	)
	for _, test := range []struct {
		name       string
		entered    string
		want       string
		wantReason relayconfig.FailureReason
	}{
		{name: "host and port", entered: "127.0.0.1:8484", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "bare host", entered: "relay.example", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "unsupported scheme", entered: "ftp://relay.example", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "port out of range", entered: "https://relay.example:99999", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "empty port on host", entered: "https://relay.example:", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "empty port on ipv6", entered: "https://[::1]:", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "empty port with query", entered: "https://relay.example:?x=1", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "empty port with share_id", entered: "https://relay.example:?share_id=1", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "empty port with bare query", entered: "https://relay.example:?", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "empty port with non-ASCII query", entered: "https://relay.example:?token=文件", want: wantEmptyPort, wantReason: relayconfig.ReasonRelayEmptyPort},
		{name: "fragment", entered: "https://relay.example#f", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "query with fragment", entered: "https://relay.example?x=1#f", want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "query with backslash", entered: `https://relay.example?x=a\b`, want: wantFormat, wantReason: relayconfig.ReasonRelayURLFormat},
		{name: "trailing space", entered: "https://relay.example ", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "space in host", entered: "https://my relay.example", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "space in port", entered: "https://relay.example: 8443", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "embedded space", entered: "https://relay.example/my team", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "space in query", entered: "https://relay.example?x=1 2", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "embedded space with share_id", entered: "https://relay.example/my team?share_id=1", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "interior BOM", entered: "wss://relay.example/\ufeff/team", want: wantWhitespace, wantReason: relayconfig.ReasonRelayWhitespace},
		{name: "numeric host", entered: "https://relay.0", want: `invalid relay URL: host "relay.0" ends in a number; use a DNS name or a canonical IP address`, wantReason: relayconfig.ReasonRelayNumericHost},
		{name: "query parameter", entered: "https://relay.example?x=1", want: wantQuery, wantReason: relayconfig.ReasonRelayDiscoveryQuery},
		{name: "reserved share_id query", entered: "https://relay.example?share_id=1", want: wantQuery, wantReason: relayconfig.ReasonRelayDiscoveryQuery},
		{name: "bare trailing question mark", entered: "https://relay.example?", want: wantQuery, wantReason: relayconfig.ReasonRelayDiscoveryQuery},
		{name: "non-ASCII query", entered: "https://relay.example?token=文件", want: wantQuery, wantReason: relayconfig.ReasonRelayDiscoveryQuery},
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
				desc, ok := relayconfig.DescribeError(err)
				if !ok || desc.Detail().Reason != test.wantReason {
					t.Fatalf("DescribeError(%v) = (%+v, %v, detail=%+v), want reason %q", err, desc, ok, desc.Detail(), test.wantReason)
				}
				if diag, ok := relayconfig.ValidationDiagnostic(err); !ok || diag != test.want {
					t.Fatalf("ValidationDiagnostic(%v) = (%q, %v), want %q", err, diag, ok, test.want)
				}
			})
		}
	}
}

// Malformed URLs must fail as usage errors before matching or reaping a saved
// pending setup, while manual access-key installation keeps routing queries and
// enforces reserved share_id directly.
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
			saved.Pending = test.pending
			store := &memoryStore{saved: saved}
			service := New(Dependencies{
				Store: store,
				Now:   func() time.Time { return now },
				HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
					t.Errorf("unexpected network request %s", req.URL)
					return nil, errors.New("unexpected request")
				}),
			})
			for _, req := range []Request{
				{URL: "127.0.0.1:8484", Operation: AddProfile},
				{URL: "https://relay.example?x=1", Operation: AddProfile, Anonymous: true},
				{URL: "127.0.0.1:8484", AccessKey: "manual-key", Operation: AddProfile},
				{URL: "https://relay.example:", AccessKey: "manual-key", Operation: AddProfile},
				{URL: "https://relay.example?share_id=1", AccessKey: "manual-key", Operation: AddProfile},
			} {
				_, err := service.Run(t.Context(), req, nil)
				if !errors.Is(err, relayconfig.ErrRelayURL) || errors.Is(err, ErrPendingSetup) {
					t.Fatalf("Run(%+v) = %v, want ErrRelayURL without ErrPendingSetup", req, err)
				}
				if store.saved.Pending == nil || store.saved.Pending.OperationID != test.pending.OperationID {
					t.Fatalf("invalid request %+v mutated pending setup: %+v", req, store.saved.Pending)
				}
			}
		})
	}

	store := &memoryStore{saved: prior()}
	service := New(Dependencies{
		Store: store,
		HTTP: fakeHTTP(func(req *http.Request) (*http.Response, error) {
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
		URL: "https://relay.example:", AccessKey: "manual-key", Operation: AddProfile,
	}, nil); !errors.Is(err, relayconfig.ErrRelayURL) {
		t.Fatalf("manual key with empty port = %v, want ErrRelayURL", err)
	} else if desc, ok := relayconfig.DescribeError(err); !ok || desc.Detail().Reason != relayconfig.ReasonRelayEmptyPort {
		t.Fatalf("manual key empty port DescribeError = (%+v, %v), want %q", desc, ok, relayconfig.ReasonRelayEmptyPort)
	}
}
