package relaysetup

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/netip"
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

func TestConsoleConsentPrecedesPublicationAndFollowsPairedRelay(t *testing.T) {
	const relay = "https://relay.example/team%2Fa/v2/ws"
	console := "https://console.example"
	now := time.Unix(100, 0)
	store := &memoryStore{saved: prior()}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	posted := 0
	deps := Dependencies{
		Store: store, Now: func() time.Time { return now },
		HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.String() != "https://relay.example/.well-known/windshare" {
				t.Fatalf("unexpected direct request: %v", r.URL)
			}
			return response(200, discovery{Version: 1, Access: "restricted", RelayURL: "wss://RELAY.example:443/team%2Fa/v2/ws/", ConsoleURL: console})
		}),
		PublicHTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			posted++
			if store.saved.Pending == nil || r.Method != http.MethodPost || r.URL.Host != "console.example" {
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
		if _, err := New(deps).Run(t.Context(), request, nil); !errors.Is(err, ErrConsoleConfirmation) || posted != before || store.saved.Pending != nil {
			t.Fatalf("unconfirmed console: %v, posts %d -> %d", err, before, posted)
		}
	}
	checkBlocked()
	confirmed := request
	confirmed.ConfirmConsole = func(ctx context.Context, prompt ConsoleConfirmation) error {
		want := ConsoleConfirmation{RelayBaseURL: relay, ConsoleOrigin: console, DeviceName: request.DeviceName}
		if store.saved.Pending != nil || posted != 0 || prompt != want {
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
	if err := other.Settings.Save(imported); err != nil {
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

func TestResumedApprovalNeverRequestsBrowserLaunch(t *testing.T) {
	now := time.Unix(100, 0)
	for _, tc := range []struct {
		name      string
		addresses []netip.Addr
	}{
		{"owner", nil},
		{"mixed account DNS", []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("::1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := prior()
			pending := expiredPending(now)
			setExpiry(pending, now.Add(time.Minute).UnixMilli())
			if tc.addresses != nil {
				pending.AccountLoginPage = "https://account.example/device"
				approval := pending.enrollment()
				approval.Account = &accountOffer{Invitation: "aW52aXRl"}
				pending.phase = awaiting{Enrollment: approval}
			}
			saved.Pending = pending
			service := New(Dependencies{
				Store: &memoryStore{saved: saved}, Now: func() time.Time { return now },
				LookupIP: func(context.Context, string, string) ([]netip.Addr, error) { return tc.addresses, nil },
				HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
					if tc.addresses == nil || r.URL.Path != "/api/enrollments/claim" {
						t.Fatal("unexpected request", r.URL)
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				}),
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var event Progress
			_, err := service.Run(ctx, Request{URL: pending.RelayURL, Operation: AddProfile}, func(progress Progress) {
				event = progress
				if event.Approval.ServiceLogin == nil || event.Approval.ServiceLogin.Status != LoginChecking {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) || event.Approval == nil || event.Approval.Source != ApprovalResumed || event.Approval.VerificationURL == "" {
				t.Fatal(err, event)
			}
			login := event.Approval.ServiceLogin
			if tc.addresses == nil && login != nil {
				t.Fatal("unexpected sign-in destination")
			}
			if tc.addresses != nil && (login == nil || login.Status != LoginUnavailable || login.URL != "") {
				t.Fatal("blocked sign-in was not distinguished from owner-only approval")
			}
		})
	}
}

func TestApprovedConsoleBoundToRecoveryAndCancellation(t *testing.T) {
	now := time.Unix(100, 0)
	saved := pendingCredential(now)
	pending := saved.Pending
	pending.RelayURL = "https://relay.example"
	if pending.validate() == nil {
		t.Fatal("missing consent in checkpoint")
	}
	pending.ApprovedConsoleOrigin = pending.ConsoleURL
	if err := pending.validate(); err != nil {
		t.Fatal(err)
	}
	work := revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.enrollment().ID}
	work.ConsoleURL = "https://changed.example"
	if work.valid() {
		t.Fatal("revocation accepted a changed console")
	}
	calls := 0
	service := New(Dependencies{Store: &memoryStore{saved: saved},
		HTTP: fakeHTTP(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected direct request"); return nil, nil }),
		PublicHTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.Path != "/api/enrollments/cancel" {
				t.Fatal(r.URL)
			}
			return response(200, struct{}{})
		})})
	if err := service.Cancel(t.Context(), pending.RelayURL); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}
