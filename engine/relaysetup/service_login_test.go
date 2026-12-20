package relaysetup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

func TestLoopbackAccountLoginSurvivesPairingResume(t *testing.T) {
	const relay = "http://127.0.0.1:8484"
	const console = "http://127.0.0.1:5174"
	const account = "127.0.0.1:5175"
	const page = "http://" + account + "/device"
	const invitation = "aW52aXRl"
	now, descriptor := nativeFixture(t)
	descriptor["relay_endpoint"] = "ws://127.0.0.1:8484/v2/ws"
	descriptor["console_url"], descriptor["account_login_page"] = console, page
	envelope := signNativeFixture(t, descriptor)
	deps := Dependencies{
		Store: &memoryStore{saved: prior()}, Now: func() time.Time { return now },
		LookupIP: func(context.Context, string, string) ([]netip.Addr, error) {
			t.Error("loopback login triggered a public address check")
			return nil, nil
		},
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case relay + "/.well-known/windshare":
				return response(200, envelope)
			case console + "/api/enrollments":
				return response(201, enrollmentResponse{ID: "id", VerificationURL: console + "/approve",
					UserCode: "PAIR", IntervalMS: 1000, ExpiresAt: now.Add(time.Minute).UnixMilli(), AccountInvitation: invitation})
			}
			t.Fatal("unexpected pairing request", r.URL)
			return nil, nil
		}),
	}
	request := Request{URL: relay, DeviceName: "Laptop", Operation: AuthorizeDevice}
	if _, err := New(deps).Run(t.Context(), request, nil); !errors.Is(err, ErrConsoleConfirmation) {
		t.Fatalf("separate loopback console must still require consent: %v", err)
	}
	request.TrustedConsoleOrigin = console
	want := ServiceLogin{Status: LoginAvailable, Host: account, URL: page + "#invite=" + invitation}
	for _, source := range []ApprovalSource{ApprovalNew, ApprovalResumed} {
		ctx, cancel := context.WithCancel(t.Context())
		var approval *DeviceApproval
		_, err := New(deps).Run(ctx, request, func(p Progress) {
			if p.Approval != nil {
				approval = p.Approval
				cancel()
			}
		})
		cancel()
		if !errors.Is(err, context.Canceled) || approval == nil || approval.Source != source || approval.VerificationURL != console+"/approve" {
			t.Fatalf("%s owner approval: %+v, %v", source, approval, err)
		}
		if approval.ServiceLogin == nil || *approval.ServiceLogin != want {
			t.Fatalf("%s login: %+v, want %+v", source, approval.ServiceLogin, want)
		}
	}
}

func TestServiceLoginUsesOnlyTheDiscoveredDestination(t *testing.T) {
	var pending PendingSetup
	pending.RelayURL = "https://relay.example"
	const invite = "aW52aXRl"
	if login, err := pending.serviceLogin(invite); err == nil || login != nil {
		t.Fatal(login, err)
	}
	pending.AccountLoginPage = "https://accounts.example:8443/device"
	login, err := pending.serviceLogin(invite)
	if err != nil || login == nil || login.Host != "accounts.example:8443" || login.URL != "https://accounts.example:8443/device#invite="+invite {
		t.Fatal(login, err)
	}
	for _, invalid := range []string{"https://other.example/login", invite + "\n"} {
		if _, err = pending.serviceLogin(invalid); err == nil {
			t.Fatalf("accepted invalid invitation %q", invalid)
		}
	}
	pending.AccountLoginPage = "http://accounts.example/device"
	if _, err = pending.serviceLogin(invite); err == nil {
		t.Fatal("accepted insecure login page")
	}
}

type loginDNSAnswer struct {
	addresses []netip.Addr
	err       error
	stall     bool
}

func TestServiceLoginDNSDuringApproval(t *testing.T) {
	public := loginDNSAnswer{addresses: []netip.Addr{netip.MustParseAddr("1.1.1.1")}}
	mixed := loginDNSAnswer{addresses: []netip.Addr{public.addresses[0], netip.IPv6Loopback()}}
	temporary := loginDNSAnswer{err: &net.DNSError{IsTemporary: true}}
	timeout := loginDNSAnswer{err: &net.DNSError{IsTimeout: true}}
	missing := loginDNSAnswer{err: &net.DNSError{IsNotFound: true}}
	stalled := loginDNSAnswer{stall: true}
	available := ServiceLogin{Status: LoginAvailable, Host: "accounts.example", URL: "https://accounts.example/device#invite=aW52aXRl"}
	unavailable := ServiceLogin{Status: LoginUnavailable}
	for _, tc := range []struct {
		name    string
		answers []loginDNSAnswer
		want    ServiceLogin
		delay   time.Duration
	}{
		{"first success", []loginDNSAnswer{public}, available, 0},
		{"temporary then success", []loginDNSAnswer{temporary, public}, available, loginLookupRetryDelay},
		{"resolver timeout then success", []loginDNSAnswer{timeout, public}, available, loginLookupRetryDelay},
		{"temporary twice", []loginDNSAnswer{temporary, temporary}, unavailable, loginLookupRetryDelay},
		{"no such host", []loginDNSAnswer{missing}, unavailable, 0},
		{"other failure", []loginDNSAnswer{{err: errors.New("resolver failed")}}, unavailable, 0},
		{"no addresses", []loginDNSAnswer{{}}, unavailable, 0},
		{"mixed addresses", []loginDNSAnswer{mixed}, unavailable, 0},
		{"retry still screens every address", []loginDNSAnswer{temporary, mixed}, unavailable, loginLookupRetryDelay},
		{"first attempt exhausts budget", []loginDNSAnswer{stalled}, unavailable, loginLookupTimeout},
		{"retry shares deadline", []loginDNSAnswer{temporary, stalled}, unavailable, loginLookupTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := observeLoginDNS(t, tc.answers)
				if got != tc.want || time.Since(start) != tc.delay {
					t.Fatalf("login=%+v after %s, want %+v after %s", got, time.Since(start), tc.want, tc.delay)
				}
			})
		})
	}
}

func observeLoginDNS(t *testing.T, answers []loginDNSAnswer) ServiceLogin {
	t.Helper()
	saved := prior()
	pending := expiredPending(time.Now())
	saved.seedPairing(pending)
	setExpiry(pending, time.Now().Add(time.Minute).UnixMilli())
	pending.AccountLoginPage = "https://accounts.example/device"
	enrolled := pending.enrollment()
	enrolled.Account = &accountOffer{Invitation: "aW52aXRl"}
	pending.phase = awaiting{Enrollment: enrolled}

	calls := 0
	service := New(Dependencies{
		Store: &memoryStore{saved: saved},
		LookupIP: func(ctx context.Context, _, host string) ([]netip.Addr, error) {
			calls++
			if host != "accounts.example" || calls > len(answers) {
				t.Errorf("unexpected DNS lookup %d for %s", calls, host)
				return nil, errors.New("unexpected lookup")
			}
			answer := answers[calls-1]
			if answer.stall {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return answer.addresses, answer.err
		},
		Network: fakeNetwork(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/enrollments/claim" {
				t.Fatal("unexpected request", r.URL)
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*loginLookupTimeout)
	defer cancel()
	var updates []ServiceLogin
	_, err := service.Run(ctx, Request{URL: pending.RelayURL, Operation: AddProfile}, func(p Progress) {
		if p.Approval == nil || p.Approval.ServiceLogin == nil {
			return
		}
		updates = append(updates, *p.Approval.ServiceLogin)
		if p.Approval.ServiceLogin.Status != LoginChecking {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || calls != len(answers) {
		t.Fatalf("lookups=%d, want %d, err=%v", calls, len(answers), err)
	}
	if len(updates) != 2 || updates[0] != (ServiceLogin{Status: LoginChecking}) {
		t.Fatalf("expected checking followed by one result, got %+v", updates)
	}
	return updates[1]
}
