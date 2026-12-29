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

const (
	consentRelay = "https://relay.example"
	pairingPosts = 3 // Enrollment, claim, and installation acknowledgement.
)

type consolePairingFixture struct {
	advertisedRelay string
	consoleOrigin   string
	posts           int
}

func (f *consolePairingFixture) run(t *testing.T, store Store, request Request) error {
	t.Helper()
	now := time.Unix(100, 0)
	network := Network{
		client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.String() != consentRelay+"/.well-known/windshare" {
				t.Fatalf("unexpected direct request: %s %v", r.Method, r.URL)
			}
			return response(http.StatusOK, discovery{Version: 1, Access: "restricted", RelayURL: f.advertisedRelay, ConsoleURL: f.consoleOrigin})
		}),
		public: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPost || r.URL.Scheme+"://"+r.URL.Host != f.consoleOrigin {
				t.Fatalf("unexpected console request: %s %v", r.Method, r.URL)
			}
			f.posts++
			switch r.URL.Path {
			case "/api/enrollments":
				return enrollmentReply(f.consoleOrigin, now)
			case "/api/enrollments/claim":
				return response(http.StatusOK, credentialResponse{ID: "id", AccessKey: "device-key"})
			case "/api/enrollments/installed":
				return response(http.StatusOK, struct{}{})
			}
			return nil, errors.New("unexpected pairing request")
		}),
	}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: network})
	_, err := service.Run(t.Context(), request, nil)
	return err
}

// The CLI tells a non-interactive user to retry with --trust-console set to
// the prompted origin. That grant, or the advertised URL itself, must pair.
func TestExplicitGrantPairsMappedIPv6Console(t *testing.T) {
	f := consolePairingFixture{advertisedRelay: consentRelay, consoleOrigin: "https://[::ffff:1.1.1.1]"}
	declined := errors.New("declined")
	var prompted string
	request := Request{URL: consentRelay, Operation: AddProfile, DeviceName: "Laptop"}
	interactive := request
	interactive.ConfirmConsole = func(_ context.Context, prompt ConsoleConfirmation) error {
		prompted = prompt.ConsoleOrigin
		return declined
	}
	if err := f.run(t, &memoryStore{saved: prior()}, interactive); !errors.Is(err, declined) || f.posts != 0 {
		t.Fatalf("declined prompt: %v, posts=%d", err, f.posts)
	}
	if prompted != "https://[::ffff:101:101]" {
		t.Fatalf("unexpected console origin in prompt: %q", prompted)
	}
	for _, grant := range []string{prompted, f.consoleOrigin} {
		store := &memoryStore{saved: prior()}
		explicit := request
		explicit.TrustedConsoleOrigin = grant
		before := f.posts
		if err := f.run(t, store, explicit); err != nil || f.posts != before+pairingPosts {
			t.Fatalf("--trust-console %s: %v, posts=%d", grant, err, f.posts-before)
		}
	}
}

// Browsers treat an IPv4 host and its IPv4-mapped IPv6 form as distinct origins.
// Approving one must not authorize pairing with the other.
func TestExplicitConsoleGrantDistinguishesIPv4AndMappedIPv6(t *testing.T) {
	const ipv4 = "https://1.1.1.1"
	const mapped = "https://[::ffff:1.1.1.1]"
	for _, tc := range []struct{ advertised, grant string }{
		{advertised: ipv4, grant: mapped},
		{advertised: mapped, grant: ipv4},
	} {
		f := consolePairingFixture{advertisedRelay: consentRelay, consoleOrigin: tc.advertised}
		request := Request{URL: consentRelay, Operation: AddProfile, DeviceName: "Laptop", TrustedConsoleOrigin: tc.grant}
		if err := f.run(t, &memoryStore{saved: prior()}, request); !errors.Is(err, ErrConsoleMismatch) || f.posts != 0 {
			t.Errorf("console %s, grant %s: %v, posts=%d; want ErrConsoleMismatch and no pairing requests", tc.advertised, tc.grant, err, f.posts)
		}
	}
}

func TestConsoleConsentPrecedesPublicationAndFollowsPairedRelay(t *testing.T) {
	const relay = consentRelay + "/team%2Fa/v2/ws"
	f := consolePairingFixture{advertisedRelay: "wss://RELAY.example:443/team%2Fa/v2/ws/", consoleOrigin: "https://console.example"}
	store := &memoryStore{saved: prior()}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	// A manual import may retain the console link. It is not consent to send
	// the machine name there on a subsequent pairing.
	manual := request
	manual.AccessKey = "manual"
	if err := f.run(t, store, manual); err != nil {
		t.Fatal(err)
	}
	checkBlocked := func() {
		t.Helper()
		before := f.posts
		if err := f.run(t, store, request); !errors.Is(err, ErrConsoleConfirmation) || f.posts != before || store.saved.onlyInstallation() != nil {
			t.Fatalf("unconfirmed console: %v, posts %d -> %d", err, before, f.posts)
		}
	}
	checkBlocked()
	confirmed := request
	confirmed.ConfirmConsole = func(ctx context.Context, prompt ConsoleConfirmation) error {
		want := ConsoleConfirmation{RelayBaseURL: relay, ConsoleOrigin: f.consoleOrigin, DeviceName: request.DeviceName}
		if store.saved.onlyInstallation() != nil || f.posts != 0 || prompt != want {
			t.Fatalf("incorrect or late prompt: got %+v, want %+v", prompt, want)
		}
		return nil
	}
	if err := f.run(t, store, confirmed); err != nil || f.posts != pairingPosts {
		t.Fatalf("approved setup: %v, posts=%d", err, f.posts)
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
	if err := f.run(t, other, request); !errors.Is(err, ErrConsoleConfirmation) || f.posts != pairingPosts {
		t.Fatal("import conferred local consent", err)
	}
	store.saved.Config = imported
	if err := f.run(t, store, request); err != nil || f.posts != 2*pairingPosts {
		t.Fatalf("known console: %v, posts=%d", err, f.posts)
	}
	f.consoleOrigin = "https://new.example"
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
