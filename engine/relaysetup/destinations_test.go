package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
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
		{"http://localhost:8040", "http://localhost:8041", false, false},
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
	const relay = "https://relay.example"
	console := "https://console.example"
	now := time.Unix(100, 0)
	store := &memoryStore{saved: prior()}
	request := Request{URL: relay, Operation: AddProfile, DeviceName: "Laptop"}
	posted := 0
	deps := Dependencies{
		Store: store, Now: func() time.Time { return now },
		HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Host != "relay.example" {
				t.Fatalf("unexpected direct request: %v", r.URL)
			}
			return response(200, discovery{Version: 1, Access: "restricted", RelayURL: relay, ConsoleURL: console})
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
		if store.saved.Pending != nil || posted != 0 || prompt != (ConsoleConfirmation{RelayOrigin: relay, ConsoleOrigin: console, DeviceName: request.DeviceName}) {
			t.Fatal("incorrect or late prompt", prompt)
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
	store.saved.Config, err = relayconfig.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Operation = AuthorizeDevice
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
					t.Fatal("unexpected request", r.URL)
					return nil, nil
				}),
			})
			ctx, cancel := context.WithCancel(t.Context())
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

type discoveryConn struct{ net.Conn }

func (discoveryConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443} }

func TestPublicDiscoveryKeepsPublicDialPolicyOnResume(t *testing.T) {
	const address = "https://node.example"
	store := &memoryStore{saved: prior()}
	lookups := 0
	public := publicdial.Policy{
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			lookups++
			return []netip.Addr{netip.MustParseAddr("192.168.1.10")}, nil
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("unexpected connection")
			return nil, errors.New("unexpected connection")
		},
	}
	deps := Dependencies{Store: store, PublicHTTP: public.Client(), HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("unexpected direct enrollment")
		}
		httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{Conn: discoveryConn{}})
		return response(200, discovery{Version: 1, Access: "restricted", RelayURL: address, ConsoleURL: address})
	})}
	// A lost response leaves the original request eligible for replay.
	original := deps.PublicHTTP
	deps.PublicHTTP = fakeHTTP(func(*http.Request) (*http.Response, error) { return nil, errors.New("lost response") })
	if _, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil); err == nil || store.saved.Pending == nil {
		t.Fatal("missing recovery record", err)
	}
	deps.PublicHTTP = original
	for pass := 1; pass <= 2; pass++ {
		_, err := New(deps).Run(t.Context(), Request{URL: address, Operation: AddProfile, DeviceName: "Test"}, nil)
		if !errors.Is(err, ErrPublicAddress) || lookups != pass {
			t.Fatalf("pass %d: %v, lookups=%d", pass, err, lookups)
		}
		raw, err := json.Marshal(store.saved.Pending)
		if err != nil {
			t.Fatal(err)
		}
		store.saved.Pending = nil
		if err := json.Unmarshal(raw, &store.saved.Pending); err != nil {
			t.Fatal(err)
		}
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
