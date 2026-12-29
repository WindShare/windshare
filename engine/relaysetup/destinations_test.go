package relaysetup

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func TestDestinationScope(t *testing.T) {
	for _, tc := range []struct {
		relay, target      string
		allowed, delegated bool
	}{
		{"wss://NODE.example:443/mount", "https://node.example/console", true, false},
		{"https://node.example", "https://console.example:8443/ui", true, true},
		{"http://localhost:8040", "http://localhost:8040", true, false},
		{"http://localhost:8040", "http://localhost:8041", true, true},
		{"http://127.0.0.1:8787", "http://localhost:5174", true, true},
		{"http://[::1]:5174", "http://[::1]:5175/device", true, true},
		{"https://localhost:5174", "https://127.0.0.1:5175/device", true, true},
		{"https://localhost", "http://localhost:5174", false, false},
		{"http://127.0.0.1", "https://192.168.1.2", false, false},
		{"https://192.168.1.50", "https://192.168.1.50/ui", true, false},
		{"https://node.example", "http://127.0.0.1", false, false},
		{"https://node.example", "https://localhost", false, false},
		{"https://node.example", "https://[::1]", false, false},
		{"https://node.example", "https://192.168.1.50", false, false},
		{"https://node.example", "https://login.local/device", false, false},
	} {
		d, err := resolveDestination(tc.relay, tc.target)
		if (err == nil) != tc.allowed || d.delegated() != tc.delegated || validLoginPage(tc.relay, tc.target) != tc.allowed {
			t.Errorf("%s -> %s: %+v, %v", tc.relay, tc.target, d, err)
		}
	}
}

// An explicit grant must normalize to the origin derived from the discovered
// console, including IPv4-mapped IPv6 literals that WHATWG keeps as IPv6.
func TestExplicitConsoleOriginMatchesDiscoveredConsole(t *testing.T) {
	for _, tc := range []struct {
		relay, console string
	}{
		{relay: "https://relay.example", console: "https://console.example"},
		{relay: "https://relay.example", console: "HTTPS://Console.Example:443/"},
		{relay: "https://relay.example", console: "https://1.1.1.1:8443"},
		{relay: "https://relay.example", console: "https://[2606:4700::1111]"},
		{relay: "https://relay.example", console: "https://[::ffff:1.1.1.1]"},
		{relay: "https://relay.example", console: "https://[::ffff:101:101]:8443/"},
		{relay: "https://relay.example", console: "https://[0:0:0:0:0:ffff:808:808]"},
		{relay: "http://127.0.0.1:8787", console: "http://[::ffff:127.0.0.1]:5174"},
	} {
		explicit, err := ParseConsoleOrigin(tc.console)
		if err != nil {
			t.Fatalf("ParseConsoleOrigin(%q): %v", tc.console, err)
		}
		d, err := resolveDestination(tc.relay, tc.console)
		if err != nil {
			t.Fatalf("resolveDestination(%q, %q): %v", tc.relay, tc.console, err)
		}
		if explicit != d.origin {
			t.Errorf("ParseConsoleOrigin(%q) = %q, discovered console origin = %q", tc.console, explicit, d.origin)
		}
	}
}

// The CLI tells a non-interactive user to retry with --trust-console set to
// the prompted origin. That grant, or the advertised URL itself, must pair.
func TestExplicitGrantPairsMappedIPv6Console(t *testing.T) {
	const relay = "https://relay.example"
	const console = "https://[::ffff:1.1.1.1]"
	now := time.Unix(100, 0)
	posted := 0
	deps := func(store Store) Dependencies {
		return Dependencies{
			Store: store, Now: func() time.Time { return now },
			Network: Network{
				client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet || r.URL.String() != relay+"/.well-known/windshare" {
						t.Fatalf("unexpected direct request: %v", r.URL)
					}
					return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
				}),
				public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodPost || r.URL.Host != "[::ffff:1.1.1.1]" {
						t.Fatalf("unexpected console request: %s %v", r.Method, r.URL)
					}
					posted++
					switch r.URL.Path {
					case "/api/enrollments":
						return response(201, enrollmentResponse{ID: "device", VerificationURL: console + "/?code=PAIR",
							UserCode: "PAIR", IntervalMS: 1000, ExpiresAt: now.Add(time.Minute).UnixMilli()})
					case "/api/enrollments/claim":
						return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
					case "/api/enrollments/installed":
						return response(200, struct{}{})
					}
					return nil, errors.New("unexpected pairing request")
				}),
			},
		}
	}
	declined := errors.New("declined")
	var prompted string
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	interactive := request
	interactive.ConfirmConsole = func(_ context.Context, prompt ConsoleConfirmation) error {
		prompted = prompt.ConsoleOrigin
		return declined
	}
	if _, err := New(deps(&memoryStore{saved: prior()})).Run(t.Context(), interactive, nil); !errors.Is(err, declined) || posted != 0 {
		t.Fatalf("declined prompt: %v, posts=%d", err, posted)
	}
	for _, grant := range []string{prompted, console} {
		store := &memoryStore{saved: prior()}
		explicit := request
		explicit.TrustedConsoleOrigin = grant
		before := posted
		if _, err := New(deps(store)).Run(t.Context(), explicit, nil); err != nil || posted != before+3 {
			t.Fatalf("--trust-console %s: %v, posts=%d", grant, err, posted-before)
		}
	}
}

// Browsers treat an IPv4 host and its IPv4-mapped IPv6 form as distinct origins.
// Approving one must not authorize pairing with the other.
func TestExplicitMappedConsoleGrantRejectsAdvertisedIPv4Console(t *testing.T) {
	const relay = "https://relay.example"
	const grant = "https://[::ffff:1.1.1.1]"
	posted := 0
	deps := Dependencies{
		Store: &memoryStore{saved: prior()},
		Network: Network{
			client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.String() != relay+"/.well-known/windshare" {
					t.Fatalf("unexpected direct request: %v", r.URL)
				}
				return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: "https://1.1.1.1"})
			}),
			public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				posted++
				return nil, errors.New("unexpected console request")
			}),
		},
	}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop", TrustedConsoleOrigin: grant}
	if _, err := New(deps).Run(t.Context(), request, nil); !errors.Is(err, ErrConsoleMismatch) || posted != 0 {
		t.Fatalf("--trust-console %s: %v, posts=%d; want ErrConsoleMismatch and no pairing requests", grant, err, posted)
	}
}

func TestConsoleConsentPrecedesPublicationAndFollowsPairedRelay(t *testing.T) {
	const relay = "https://relay.example/team%2Fa/v2/ws"
	console := "https://console.example"
	now := time.Unix(100, 0)
	store := &memoryStore{saved: prior()}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	posted := 0
	deps := Dependencies{
		Store: store, Now: func() time.Time { return now },
		Network: Network{
			client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.String() != "https://relay.example/.well-known/windshare" {
					t.Fatalf("unexpected direct request: %v", r.URL)
				}
				return response(200, discovery{Version: 1, Access: "restricted", RelayURL: "wss://RELAY.example:443/team%2Fa/v2/ws/", ConsoleURL: console})
			}),
			public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				posted++
				if r.Method != http.MethodPost || r.URL.Host != "console.example" {
					t.Fatal("request without a committed destination")
				}
				switch r.URL.Path {
				case "/api/enrollments":
					return response(201, enrollmentResponse{ID: "device", VerificationURL: console + "/?code=PAIR",
						UserCode: "PAIR", IntervalMS: 1000, ExpiresAt: now.Add(time.Minute).UnixMilli()})
				case "/api/enrollments/claim":
					return response(200, credentialResponse{ID: "id", AccessKey: "device-key"})
				case "/api/enrollments/installed":
					return response(200, struct{}{})
				}
				return nil, errors.New("unexpected pairing request")
			}),
		},
	}
	// A manual import may retain the console link. It is not consent to send
	// the machine name there on a subsequent pairing.
	manual := request
	manual.AccessKey = "manual"
	if _, err := New(deps).Run(t.Context(), manual, nil); err != nil {
		t.Fatal(err)
	}
	checkBlocked := func() {
		t.Helper()
		before := posted
		if _, err := New(deps).Run(t.Context(), request, nil); !errors.Is(err, ErrConsoleConfirmation) || posted != before || store.saved.onlyInstallation() != nil {
			t.Fatalf("unconfirmed console: %v, posts %d -> %d", err, before, posted)
		}
	}
	checkBlocked()
	confirmed := request
	confirmed.ConfirmConsole = func(ctx context.Context, prompt ConsoleConfirmation) error {
		want := ConsoleConfirmation{RelayBaseURL: relay, ConsoleOrigin: console, DeviceName: request.DeviceName}
		if store.saved.onlyInstallation() != nil || posted != 0 || prompt != want {
			t.Fatalf("incorrect or late prompt: got %+v, want %+v", prompt, want)
		}
		return nil
	}
	if _, err := New(deps).Run(t.Context(), confirmed, nil); err != nil || posted != 3 {
		t.Fatalf("approved setup: %v, posts=%d", err, posted)
	}
	encoded, err := relayconfig.Encode(store.saved.Config)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("approved_console_origin")) {
		t.Fatal("consent was exported")
	}
	imported, err := relayconfig.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Operation = AuthorizeDevice
	other := FileStore{Settings: relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}}
	if err := other.Settings.Replace(imported); err != nil {
		t.Fatal(err)
	}
	otherDeps := deps
	otherDeps.Store = other
	if _, err := New(otherDeps).Run(t.Context(), request, nil); !errors.Is(err, ErrConsoleConfirmation) || posted != 3 {
		t.Fatal("import conferred local consent", err)
	}
	store.saved.Config = imported
	if _, err := New(deps).Run(t.Context(), request, nil); err != nil || posted != 6 {
		t.Fatalf("known console: %v, posts=%d", err, posted)
	}
	console = "https://new.example"
	checkBlocked()
}

func TestApprovedConsoleBoundToRecoveryAndCancellation(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	pending := saved.onlyInstallation()
	pending.RelayURL = "https://relay.example"
	if pending.validate() == nil {
		t.Fatal("missing consent in checkpoint")
	}
	pending.ApprovedConsoleOrigin = pending.ConsoleURL
	if err := pending.validate(); err != nil {
		t.Fatal(err)
	}
	work := revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.EnrollmentID}
	if work.valid() {
		t.Fatal("revocation without a key digest could target an installed key")
	}
	work.KeyDigest = relayconfig.CredentialDigest(pending.Credential.AccessKey)
	if !work.valid() {
		t.Fatal("valid revocation rejected")
	}
	work.ConsoleURL = "https://changed.example"
	if work.valid() {
		t.Fatal("revocation accepted a changed console")
	}
	calls := 0
	service := New(Dependencies{Store: &memoryStore{saved: saved},
		Network: publicTestNetwork(t, func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != "/api/enrollments/cancel" {
				t.Fatal(r.URL)
			}
			return response(200, struct{}{})
		}),
	})
	if err := service.Cancel(t.Context(), pending.RelayURL); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}
