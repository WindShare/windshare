package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"testing"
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
		HTTP: fakeHTTP(func(r *http.Request) (*http.Response, error) {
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
