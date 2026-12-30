package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

type memoryStore struct {
	saved       Snapshot
	failInstall bool
}

func (snapshot Snapshot) revocationFor(address string) (revocation, bool) {
	for _, work := range snapshot.revocations {
		if sameRelay(address, work.RelayURL) {
			return work, true
		}
	}
	return revocation{}, false
}

func (s Snapshot) onlyInstallation() *installationRecord {
	if len(s.installations) > 1 {
		panic("ambiguous single-relay fixture")
	}
	for _, pending := range s.installations {
		return pending
	}
	return nil
}

func (s *Snapshot) seedInstallation(pending *installationRecord) {
	s.installations = nil
	if pending != nil {
		pending.RelayRevision = s.relayRevision(pending.RelayURL)
		s.trackInstallation(pending)
	}
}

func clone(config Snapshot) Snapshot {
	config.revocations = maps.Clone(config.revocations)
	config.Profiles = slices.Clone(config.Profiles)
	config.SelectionOrder = slices.Clone(config.SelectionOrder)
	config.installations = maps.Clone(config.installations)
	config.observedPublicRelays = nil
	for id, entry := range config.installations {
		pending := *entry
		config.installations[id] = &pending
	}
	return config
}
func (store *memoryStore) WithRevocation(_ context.Context, _ string, action func() error) error {
	return action()
}
func (store *memoryStore) PairingRevision(ctx context.Context, address string) (PairingRevision, error) {
	return store.saved.relayRevision(address), ctx.Err()
}
func (store *memoryStore) Load() (Snapshot, error) { return clone(store.saved), nil }
func (store *memoryStore) Save(config Snapshot) error {
	if store.failInstall && len(config.installations) == 0 && len(config.revocations) == 0 {
		return errors.New("disk unavailable")
	}
	if config.SettingsRevision() != store.saved.SettingsRevision() {
		if err := config.Config.Validate(); err != nil {
			return err
		}
	}
	for _, pending := range config.installations {
		if err := pending.validate(); err != nil {
			return err
		}
	}
	config.ConsoleApprovals = config.ConsoleApprovals.Retain(config.Config)
	store.saved = clone(config)
	return nil
}
func (store *memoryStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	current := clone(store.saved)
	if err := change(&current); err != nil {
		return Snapshot{}, err
	}
	if err := store.Save(current); err != nil {
		return Snapshot{}, err
	}
	return clone(current), nil
}

type fakeHTTP func(*http.Request) (*http.Response, error)

func fakeNetwork(client fakeHTTP) Network {
	return Network{client: client}
}

func publicTestNetwork(t *testing.T, client fakeHTTP) Network {
	t.Helper()
	return Network{
		client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			t.Fatal("expected public dial", r.URL)
			return nil, nil
		}),
		public: client,
	}
}

func (client fakeHTTP) Do(request *http.Request) (*http.Response, error) { return client(request) }
func response(status int, value any) (*http.Response, error) {
	body, _ := json.Marshal(value)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}
func prior() Snapshot {
	return Snapshot{FrontURL: "https://chosen.example", Profiles: []relayprofile.Candidate{{PublicURL: "https://public.example"}},
		SelectionOrder: []string{"https://public.example"}}
}
func TestOrdinaryAdditionPreservesSelectionAndFrontend(t *testing.T) {
	store := &memoryStore{saved: prior()}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/.well-known/windshare" {
			t.Fatal(req.URL)
		}
		return response(200, map[string]any{"version": 1, "access": "open", "relay_url": "https://open.example", "frontend_url": "https://suggested.example"})
	})})
	result, err := service.Run(t.Context(), Request{URL: "https://open.example", Operation: AddProfile}, nil)
	if err != nil || len(store.saved.Profiles) != 2 || result.FrontURL != "https://chosen.example" ||
		!slices.Equal(result.ActiveRelays, []string{"https://public.example", "https://open.example"}) || !result.Enabled {
		t.Fatalf("unexpected installation: %+v %v", result, err)
	}
	store.saved.SelectionOrder = nil
	result, err = service.Run(t.Context(), Request{URL: "https://open.example", Operation: AddProfile}, nil)
	if err != nil || len(result.ActiveRelays) != 0 {
		t.Fatalf("ordinary addition replaced an explicit empty selection: %+v %v", result, err)
	}
	if _, err = service.Run(t.Context(), Request{URL: "https://open.example", Operation: AuthorizeDevice}, nil); err == nil || !strings.Contains(err.Error(), "does not support device pairing") {
		t.Fatal("explicit authorization did not require pairing support", err)
	}
}

func TestDiscoveryIdentifiesTheEndpointOfTheAdvertisedRelay(t *testing.T) {
	const base = "https://relay.example/team/v2/ws"
	store := &memoryStore{saved: prior()}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		return response(200, map[string]any{"version": 1, "access": "open", "relay_url": base})
	})})
	if _, err := service.Run(t.Context(), Request{URL: base + "/v2/ws", Operation: AddProfile}, nil); err == nil || !strings.Contains(err.Error(), base) || len(store.saved.Profiles) != 1 {
		t.Fatalf("copied endpoint: %v, profiles %v", err, store.saved.Profiles)
	}
	if _, err := service.Run(t.Context(), Request{URL: base, Operation: AddProfile}, nil); err != nil || len(store.saved.Profiles) != 2 {
		t.Fatalf("advertised nested mount: %v", err)
	}
}

func TestFirstRelayDoesNotAcquireFrontendAuthorityFromDiscovery(t *testing.T) {
	store := &memoryStore{saved: Snapshot{ConfiguredOnly: true}}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
		return response(200, map[string]any{"version": 1, "access": "open", "relay_url": "https://open.example", "frontend_url": "https://suggested.example"})
	})})
	result, err := service.Run(t.Context(), Request{URL: "https://open.example", Operation: AddProfile}, nil)
	if err != nil || result.FrontURL != "" || store.saved.FrontURL != "" || !store.saved.ConfiguredOnly ||
		!slices.Equal(result.ActiveRelays, []string{"https://open.example"}) || !result.Enabled {
		t.Fatal(result, store.saved.Config, err)
	}
}
func acceptConsole(context.Context, ConsoleConfirmation) error { return nil }

func TestPrivateEnrollmentResumesClaimedInstallationWithoutChangingSelectionsEarly(t *testing.T) {
	store := &memoryStore{saved: prior(), failInstall: true}
	now := time.Unix(100, 0)
	claims, confirmations, requests, waits := 0, 0, 0, 0
	loginReady := make(chan struct{})
	var claimDigest string
	client := fakeHTTP(func(req *http.Request) (*http.Response, error) {
		var body map[string]string
		if req.Body != nil {
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("setup acquired administrator authority")
		}
		switch req.URL.Path {
		case "/.well-known/windshare":
			return response(200, map[string]any{"version": 1, "access": "restricted", "relay_url": "https://private.example",
				"console_url": "https://console.example", "frontend_url": "https://suggested.example", "managed_turn": true,
				"account_login_page": "https://accounts.example/device"})
		case "/api/enrollments":
			requests++
			claimDigest = body["claim_digest"]
			if store.saved.onlyInstallation() != nil || claimDigest == "" {
				t.Fatal("browser request must have a digest without persisting a setup")
			}
			return response(200, map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH", "account_invitation": "aW52aXRl", "verification_uri_complete": "https://console.example/?code=ABCD-EFGH", "expires_at": now.Add(time.Minute).UnixMilli(), "interval_ms": 5000})
		case "/api/enrollments/claim":
			claims++
			if claims == 1 {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(interruptedBody{})}, nil
			}
			if claims == 2 {
				return response(503, map[string]any{"error": "temporarily_unavailable", "retry_after_ms": 1000})
			}
			if body["claim_secret"] == "" || store.saved.onlyInstallation() != nil {
				t.Fatal("unexpected persistent state before claim")
			}
			return response(200, map[string]string{"access_key": "client-only-key", "credential_id": "credential"})
		case "/api/enrollments/installed":
			confirmations++
			if store.saved.onlyInstallation().Credential.AccessKey != "client-only-key" || len(store.saved.Profiles) != 1 ||
				!slices.Equal(store.saved.SelectionOrder, []string{"https://public.example"}) {
				t.Fatal("incomplete setup changed the active selection")
			}
			return response(200, map[string]bool{"ok": true})
		default:
			t.Fatalf("unexpected endpoint: %s", req.URL)
			return nil, nil
		}
	})
	dependencies := Dependencies{Store: store, Network: Network{client: client, public: client}, Now: func() time.Time { return now },
		LookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		},
		Wait: func(_ context.Context, delay time.Duration) error {
			waits++
			select {
			case <-loginReady:
			case <-time.After(2 * time.Second):
				t.Fatal("login not reported during polling")
			}
			if delay != 5*time.Second {
				t.Fatal(delay)
			}
			now = now.Add(delay)
			return nil
		}}
	request := Request{URL: "https://private.example", DeviceName: "Laptop", ConfirmConsole: acceptConsole, Operation: AuthorizeDevice}
	var login *ServiceLogin
	if _, err := New(dependencies).Run(t.Context(), request, func(event Progress) {
		if event.Approval != nil {
			login = event.Approval.ServiceLogin
			if login.Status == LoginAvailable {
				close(loginReady)
			}
		}
	}); err == nil {
		t.Fatal("disk failure was not surfaced")
	}
	if login == nil || login.URL != "https://accounts.example/device#invite=aW52aXRl" {
		t.Fatalf("lost the account login destination during enrollment: %v", login)
	}
	if store.saved.onlyInstallation() == nil || !store.saved.onlyInstallation().ManagedTurn || store.saved.onlyInstallation().Credential.AccessKey != "client-only-key" || len(store.saved.Profiles) != 1 {
		t.Fatal("lost pending installation")
	}
	store.failInstall = false
	result, err := New(dependencies).Run(t.Context(), request, nil)
	if err != nil || result.CredentialID != "credential" || requests != 1 || claims != 3 || confirmations != 2 || waits != 2 {
		t.Fatalf("recovery repeated enrollment: %+v %v", result, err)
	}
	if len(store.saved.Profiles) != 2 || !store.saved.Profiles[1].ManagedTurn || store.saved.onlyInstallation() != nil || store.saved.FrontURL != "https://chosen.example" ||
		!slices.Equal(store.saved.SelectionOrder, []string{"https://public.example", "https://private.example"}) {
		t.Fatal("private selection did not commit atomically")
	}
}
func TestInterruptedApprovalLeavesPriorConfiguration(t *testing.T) {
	store := &memoryStore{saved: prior()}
	now := time.Unix(100, 0)
	client := fakeHTTP(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/.well-known/windshare":
			return response(200, map[string]any{"version": 1, "access": "restricted", "relay_url": "https://private.example", "console_url": "https://console.example"})
		case "/api/enrollments":
			return response(200, map[string]any{"enrollment_id": "pending", "user_code": "ABCD-EFGH", "verification_uri_complete": "https://console.example/", "expires_at": now.Add(time.Minute).UnixMilli(), "interval_ms": 5000})
		case "/api/enrollments/claim":
			return response(202, map[string]any{"error": "authorization_pending", "retry_after_ms": 5000})
		case "/api/enrollments/cancel":
			return response(200, map[string]bool{"ok": true})
		default:
			t.Fatal(req.URL)
			return nil, nil
		}
	})
	service := New(Dependencies{Store: store, Network: Network{client: client, public: client}, Now: func() time.Time { return now }, Wait: func(context.Context, time.Duration) error { return context.Canceled }})
	if _, err := service.Run(t.Context(), Request{URL: "https://private.example", DeviceName: "Laptop", ConfirmConsole: acceptConsole, Operation: AddProfile}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != 1 {
		t.Fatal("interruption persisted an approval or changed configuration")
	}
}

func TestCancelDistinguishesInvalidURLFromMissingSetup(t *testing.T) {
	store := &memoryStore{saved: prior()}
	service := New(Dependencies{Store: store, Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("cancellation without pending setup contacted %s", req.URL)
		return nil, nil
	})})
	if err := service.Cancel(t.Context(), "https://private.example"); !errors.Is(err, ErrNoPendingSetup) {
		t.Fatalf("valid URL without pending setup: %v", err)
	}
	for _, address := range []string{"not a relay", "private.example:443", "https://private.example?share_id=1"} {
		err := service.Cancel(t.Context(), address)
		if !errors.Is(err, relayconfig.ErrRelayURL) || errors.Is(err, ErrNoPendingSetup) {
			t.Fatalf("Cancel(%q) = %v, want invalid relay URL", address, err)
		}
	}
	if store.saved.onlyInstallation() != nil || !slices.Equal(store.saved.Profiles, prior().Profiles) {
		t.Fatal("cancellation without pending setup changed settings")
	}
}

func TestSettingsChangedBeforePendingIsSavedOnlyAsksToStartAgain(t *testing.T) {
	for _, access := range []string{"open", "restricted"} {
		t.Run(access, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(*http.Request) (*http.Response, error) {
				store.saved.importID = "new-import"
				return response(200, map[string]any{"version": 1, "access": access, "relay_url": "https://private.example",
					"console_url": "https://private.example"})
			})})
			_, err := service.Run(t.Context(), Request{URL: "https://private.example", DeviceName: "Laptop", Operation: AddProfile}, nil)
			if !errors.Is(err, ErrSettingsChanged) || store.saved.onlyInstallation() != nil {
				t.Fatalf("Run = %v, pending=%v", err, store.saved.onlyInstallation())
			}
		})
	}
}
