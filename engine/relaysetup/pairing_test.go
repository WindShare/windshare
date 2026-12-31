package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestOptionalLoginDoesNotBlockNativeSetup(t *testing.T) {
	const address = "https://node.example"
	for _, tc := range []struct {
		name, page, invitation string
		guest                  bool
	}{
		{"guest", "https://accounts.internal/device", "", true},
		{"owner", "https://accounts.internal/device", "aW52aXRl", false},
		{"remote relay advertises loopback", "https://127.0.0.1:5175/device", "aW52aXRl", false},
		{"malformed invitation", "https://accounts.example/device", "not an invitation", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, d := nativeFixture(t)
			d["console_url"], d["account_login_page"], d["public_relay"] = address, tc.page, serviceauthority.RelayAnonymous
			envelope := signNativeFixture(t, d)
			store := &memoryStore{saved: prior()}
			client := fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/windshare" {
					return response(200, envelope)
				}
				if tc.guest || r.URL.Host != "node.example" {
					t.Fatal("unexpected pairing request", r.URL)
				}
				switch r.URL.Path {
				case "/api/enrollments":
					return response(201, enrollmentResponse{ID: "id", VerificationURL: address + "/approve", UserCode: "PAIR", IntervalMS: 1000, ExpiresAt: now.Add(time.Minute).UnixMilli(), AccountInvitation: tc.invitation})
				case "/api/enrollments/claim":
					return response(200, credentialResponse{ID: "id", AccessKey: "test", Role: relayprofile.Owner})
				case "/api/enrollments/installed":
					return response(200, struct{}{})
				}
				t.Fatal(r.URL)
				return nil, nil
			})
			service := New(Dependencies{Store: store, Network: Network{client: client}, Now: func() time.Time { return now }, LookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
				t.Fatal("invalid login triggered a lookup")
				return nil, nil
			}})
			var approval *DeviceApproval
			_, err := service.Run(t.Context(), Request{URL: address, DeviceName: "Laptop", Operation: AddProfile, Anonymous: tc.guest}, func(p Progress) {
				if p.Approval != nil {
					approval = p.Approval
				}
			})
			if err != nil || len(store.saved.Profiles) != 2 || store.saved.onlyInstallation() != nil {
				t.Fatal(err)
			}
			if tc.guest {
				if approval != nil || store.saved.Profiles[1].AccessKey != "" {
					t.Fatal("guest entered owner pairing")
				}
			} else if approval == nil || approval.VerificationURL != address+"/approve" || approval.ServiceLogin == nil || approval.ServiceLogin.Status != LoginUnavailable || store.saved.Profiles[1].Role != relayprofile.Owner {
				t.Fatal("owner pairing did not survive an unavailable login", approval)
			}
		})
	}
}

func TestGuestSwitchRechecksRelayAccessAndOriginalRevision(t *testing.T) {
	const address = "https://node.example"
	for _, scenario := range []string{"key-before-click", "key-during-discovery", "access-closed", "setup-cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			saveKey := func() {
				store.saved.Profiles = append(store.saved.Profiles, store.saved.CredentialProfile(address, "new-key"))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dismissed := false
			service := New(Dependencies{Store: store, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/.well-known/windshare":
					access := "open"
					if dismissed {
						switch scenario {
						case "key-during-discovery":
							saveKey()
						case "access-closed":
							access = "restricted"
						}
					}
					return response(200, discovery{Version: 1, Platform: "native", Access: access, RelayURL: address, ConsoleURL: address})
				case "/api/enrollments":
					return enrollmentReply(address, time.Now())
				case "/api/enrollments/cancel":
					dismissed = true
					if scenario == "setup-cancelled" {
						cancel()
					}
					return response(200, struct{}{})
				}
				t.Fatalf("unexpected endpoint %s", r.URL.Path)
				return nil, nil
			})})
			_, err := service.Run(ctx, Request{URL: address, Operation: AddProfile, DeviceName: "Laptop"}, func(p Progress) {
				if p.Approval == nil {
					return
				}
				if scenario == "key-before-click" {
					saveKey()
				}
				if p.Approval.ConnectAsGuest == nil || !p.Approval.ConnectAsGuest() {
					t.Fatal("open relay did not offer a guest switch")
				}
			})
			if !dismissed || err == nil {
				t.Fatal("guest choice must dismiss approval without installing", err)
			}
			switch scenario {
			case "key-before-click", "key-during-discovery":
				if !errors.Is(err, ErrSettingsChanged) || len(store.saved.Profiles) != 2 || store.saved.Profiles[1].AccessKey != "new-key" {
					t.Fatal("stale guest choice replaced the credential", err)
				}
			default:
				if store.saved.ProfileNumber(address) != 0 || (scenario == "setup-cancelled" && !errors.Is(err, context.Canceled)) {
					t.Fatal("guest installed despite cancellation or restricted access", err)
				}
			}
		})
	}
}

func TestExplicitConsoleConstraintPrecedesResumeAndRevocation(t *testing.T) {
	saved := pendingCredential(time.Now())
	pending := saved.onlyInstallation()
	pending.RelayURL = "https://relay.example"
	pending.ApprovedConsoleOrigin = pending.ConsoleURL
	store := &memoryStore{saved: saved}
	client := fakeHTTP(func(r *http.Request) (*http.Response, error) { t.Fatal("unexpected request", r.URL); return nil, nil })
	service := New(Dependencies{Store: store, Network: Network{client: client, public: client}})
	_, err := service.Run(t.Context(), Request{Operation: AuthorizeDevice, URL: pending.RelayURL, TrustedConsoleOrigin: "https://other.example"}, func(Progress) { t.Fatal("stale approval published") })
	if !errors.Is(err, ErrConsoleMismatch) || store.saved.onlyInstallation() != saved.onlyInstallation() || len(store.saved.revocations) != len(saved.revocations) {
		t.Fatal(err)
	}
}

func TestInitialDialFailureReleasesSetupForManualImport(t *testing.T) {
	const relay = "https://relay.example"
	const console = "https://console.example"
	offline := errors.New("offline")
	for _, tc := range []struct {
		name, ip string
		want     error
	}{
		{"private address", "192.168.1.2", ErrPublicAddress},
		{"direct connection unavailable", "1.1.1.1", offline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{saved: prior()}
			public := publicdial.Policy{
				Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr(tc.ip)}, nil
				},
				Dial: func(context.Context, string, string) (net.Conn, error) { return nil, offline },
			}
			service := New(Dependencies{Store: store, Network: Network{public: public.PublicClient(), client: fakeHTTP(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "relay.example" {
					return nil, errors.New("offline")
				}
				return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
			})}})
			_, err := service.Run(t.Context(), Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop", TrustedConsoleOrigin: console}, nil)
			if !errors.Is(err, tc.want) || store.saved.onlyInstallation() != nil {
				t.Fatal(err, store.saved.onlyInstallation())
			}
			_, err = service.Run(t.Context(), Request{URL: "https://another.example", Operation: AddProfile, AccessKey: "manual"}, nil)
			if err != nil || len(store.saved.Profiles) != 2 {
				t.Fatal("manual import blocked", err)
			}
		})
	}
}

func TestInvalidConsoleOnlyBlocksPairing(t *testing.T) {
	const relay = "https://node.example"
	now, descriptor := nativeFixture(t)
	descriptor["console_url"], descriptor["public_relay"] = "https://console.internal", serviceauthority.RelayAnonymous
	envelope := signNativeFixture(t, descriptor)
	store := &memoryStore{saved: prior()}
	service := New(Dependencies{Store: store, Now: func() time.Time { return now }, Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Host != "node.example" {
			t.Fatal("unexpected pairing request", r.URL)
		}
		return response(200, envelope)
	})})
	request := Request{Operation: AddProfile, URL: relay, DeviceName: "Laptop"}
	if _, err := service.Run(t.Context(), request, nil); !errors.Is(err, ErrInvalidDestination) || store.saved.onlyInstallation() != nil || len(store.saved.Profiles) != 1 {
		t.Fatal("invalid console silently installed a guest", err)
	}
	request.Anonymous = true
	if _, err := service.Run(t.Context(), request, nil); err != nil {
		t.Fatal(err)
	}
	request.Anonymous, request.AccessKey = false, "manual-key"
	if _, err := service.Run(t.Context(), request, nil); err != nil {
		t.Fatal(err)
	}
	profile := store.saved.Profiles[1]
	if profile.AccessKey != request.AccessKey || profile.Node.NodeKey == "" || profile.ConsoleURL != "" {
		t.Fatal("manual import lost node identity or kept an invalid console")
	}
}

func TestOwnerClaimAndLoginLookupAreIndependent(t *testing.T) {
	for _, winner := range []string{"owner", "owner during retry delay", "login"} {
		t.Run(winner, func(t *testing.T) {
			now := time.Unix(100, 0)
			saved := prior()
			pending := approvalFixture(now)
			pending.Enrollment.ExpiresAt = now.Add(2 * time.Second).UnixMilli()
			pending.AccountLoginPage = "https://accounts.example/device"
			pending.Enrollment.Account = &accountOffer{Invitation: "aW52aXRl"}
			var updates []*DeviceApproval
			checking := make(chan struct{})
			checked := make(chan struct{})
			stopped := make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			service := New(Dependencies{Store: &memoryStore{saved: saved}, Now: func() time.Time { return now },
				LookupIP: func(ctx context.Context, _, host string) ([]netip.Addr, error) {
					if host != "accounts.example" || len(updates) != 1 || updates[0].UserCode != pending.Enrollment.UserCode || updates[0].ServiceLogin.Status != LoginChecking || updates[0].ServiceLogin.URL != "" {
						t.Error("owner code must precede DNS")
					}
					if winner == "owner during retry delay" {
						return nil, &net.DNSError{IsTemporary: true}
					}
					defer close(stopped)
					close(checking)
					if winner == "owner" {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
				},
				Wait: func(ctx context.Context, _ time.Duration) error {
					defer close(stopped)
					close(checking)
					<-ctx.Done()
					return ctx.Err()
				},
				Network: fakeNetwork(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/enrollments/installed" {
						select {
						case <-stopped:
						default:
							t.Error("unjoined account lookup")
						}
						return response(200, struct{}{})
					}
					if req.URL.Path != "/api/enrollments/claim" {
						t.Fatal(req.URL)
					}
					started := checking
					if winner == "login" {
						started = checked
					}
					select {
					case <-started:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return response(200, credentialResponse{ID: "id", AccessKey: "owner", Role: relayprofile.Owner})
				})})
			result, err := service.finishApproval(ctx, pending, nil, func(p Progress) {
				if p.Approval == nil {
					return
				}
				updates = append(updates, p.Approval)
				if p.Approval.ServiceLogin.Status == LoginAvailable {
					close(checked)
				}
			})
			if err != nil || result.CredentialID != "id" {
				t.Fatal("owner claim blocked by lookup", err)
			}
			if winner != "login" {
				if len(updates) != 1 {
					t.Fatal("stale login appeared after claim")
				}
			} else if len(updates) != 2 || updates[0].ServiceLogin.Status != LoginChecking || updates[1].ServiceLogin.URL != "https://accounts.example/device#invite=aW52aXRl" {
				t.Fatal("missing checked login")
			}
		})
	}
}
