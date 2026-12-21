package relayset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestCandidateRejectsAmbiguousAddressesAndInvalidHeaderValues(t *testing.T) {
	for _, candidate := range []Candidate{
		{}, {PublicURL: "https://user:password@relay.example"},
		{PublicURL: "https://relay.example#private"},
		{PublicURL: "https://relay.example?%73hare_id=preselected"},
		{PublicURL: "https://relay.example?share_id=x;another=y"},
		{PublicURL: "https://relay.example", Authorization: StaticKey("token\r\nInjected: value")},
		{PublicURL: "https://relay.example", Authorization: StaticKey("with spaces")},
		{PublicURL: "https://relay.example", Authorization: StaticKey(strings.Repeat("x", MaxAccessKeyBytes+1))},
	} {
		if err := candidate.Validate(); !errors.Is(err, ErrCandidate) {
			t.Fatalf("candidate %q error = %v, want ErrCandidate", candidate.PublicURL, err)
		}
	}
	for _, raw := range []string{"https://relay.example?%73hare_id=preselected", "https://relay.example?share_id=x;another=y"} {
		if err := (Candidate{PublicURL: raw}).Validate(); !errors.Is(err, ErrReservedRelayQuery) {
			t.Fatalf("reserved query %q error = %v, want ErrReservedRelayQuery", raw, err)
		}
	}
	for _, pair := range [][]Candidate{
		{{PublicURL: "https://relay.example"}, {PublicURL: "wss://RELAY.example:443/"}},
		{{PublicURL: "http://a.example?x=1"}, {PublicURL: "http://a.example?x=2"}},
	} {
		if _, err := PublicURLs(pair); !errors.Is(err, ErrCandidate) || !errors.Is(err, ErrDuplicateRelayIdentity) {
			t.Fatalf("competing aliases %+v error = %v, want ErrDuplicateRelayIdentity", pair, err)
		}
	}
	candidate := Candidate{PublicURL: "https://relay.example?region=one", Authorization: StaticKey("private-token")}
	urls, err := PublicURLs([]Candidate{candidate})
	if err != nil || len(urls) != 1 || urls[0] != candidate.PublicURL {
		t.Fatalf("public addresses=%v error=%v", urls, err)
	}
	encoded, err := json.Marshal(candidate)
	if err != nil || strings.Contains(string(encoded), candidate.reserveAuthorization(false).Bearer) {
		t.Fatal("generic candidate serialization exposed registration authority")
	}
}

func TestRegistrationCredentialCannotFollowRedirect(t *testing.T) {
	requests := make(chan string, 2)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Header.Get("Authorization"):
		default:
		}
		http.Redirect(w, r, "/other-deployment/v2/ws", http.StatusTemporaryRedirect)
	}))
	config := newSenderRelayTestConfig(t, nil, nil, nil)
	config.Candidate = Candidate{PublicURL: "https://relay.example", Authorization: StaticKey("bound-token")}
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	defer lifecycle.StopRecovery()
	dial := lifecycle.registrationDialOptions(config.Candidate.reserveAuthorization(false))
	dial.HTTPClient.Transport = server.Client().Transport
	_, err = relayv2.DialSender(t.Context(), relayv2.SenderConfig{
		RelayBaseURL: config.Candidate.PublicURL, Init: config.Fresh, SenderPrivateKey: config.PrivateKey,
		ResumeToken: config.ResumeToken, Descriptor: config.Descriptor,
		Dial: dial,
	})
	if err == nil {
		t.Fatal("redirect accepted")
	}
	if len(requests) != 1 || <-requests != "Bearer bound-token" {
		t.Fatal("credential was omitted or followed a redirect")
	}
}

func TestStopDoesNotUseDeploymentRegistrationAuthority(t *testing.T) {
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Header.Get("Authorization"):
		default:
			t.Error("unexpected retry during a long server cooldown")
		}
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	endpoint := &senderRelayTestEndpoint{accept: func(context.Context) (*relayv2.Channel, error) { return nil, nil }}
	config := newSenderRelayTestConfig(t, endpoint, nil, nil)
	config.Candidate = Candidate{PublicURL: server.URL, Authorization: StaticKey("register-only")}
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.Cleanup(t.Context()); err == nil {
		t.Fatal("expected unavailable STOP")
	}
	if len(requests) != 1 || <-requests != "" {
		t.Fatal("STOP used deployment registration authority")
	}
}

func TestCleanupAcceptsOnlyAuthenticatedAbsence(t *testing.T) {
	challenge := v2.Challenge{Purpose: v2.ChallengeStop, ExpiresAtUnixSeconds: uint64(time.Now().Add(time.Minute).Unix())}
	challenge.ID[0], challenge.Nonce[0] = 1, 2
	encoded, err := challenge.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		sendChallenge bool
		code          v2.ErrorCode
	}{
		{"absent", true, v2.ErrorNotFound},
		{"early absence", false, v2.ErrorNotFound},
		{"invalid proof", true, v2.ErrorInvalidProof},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal, err := (v2.ErrorFrame{Code: tc.code}).MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				socket, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer socket.CloseNow()
				ctx := r.Context()
				if _, _, err := socket.Read(ctx); err != nil {
					t.Error(err)
					return
				}
				if tc.sendChallenge {
					if err := socket.Write(ctx, websocket.MessageBinary, encoded); err != nil {
						t.Error(err)
						return
					}
					if _, _, err := socket.Read(ctx); err != nil {
						t.Error(err)
						return
					}
				}
				if err := socket.Write(ctx, websocket.MessageBinary, refusal); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			initial := &senderRelayTestEndpoint{}
			config := newSenderRelayTestConfig(t, initial, nil, nil)
			config.Candidate = Candidate{PublicURL: server.URL}
			lifecycle, err := NewSenderLifecycle(config)
			if err != nil {
				t.Fatal(err)
			}
			err = lifecycle.Cleanup(t.Context())
			switch {
			case !tc.sendChallenge:
				if !errors.Is(err, relayv2.ErrProtocol) {
					t.Fatalf("early refusal = %v", err)
				}
			case tc.code == v2.ErrorNotFound:
				if err != nil {
					t.Fatal(err)
				}
			default:
				if e, ok := errors.AsType[*relayv2.RelayError](err); !ok || e.Code != tc.code {
					t.Fatalf("cleanup lost refusal: %v", err)
				}
			}
			if initial.closeCalls.Load() != 1 {
				t.Fatal("cleanup did not retire the local connection exactly once")
			}
		})
	}
}

func TestCleanupSkipsStopWhenNoUpgradeReachedRelay(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	clock := newSenderRelayTestClock()
	ctx, stop := context.WithCancel(t.Context())
	clock.wait = func(context.Context, time.Duration, <-chan struct{}) error { stop(); return context.Canceled }
	config := newSenderRelayTestConfig(t, nil, nil, clock)
	config.Candidate = Candidate{PublicURL: server.URL}
	lifecycle, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("startup wait = %v, want caller cancellation", err)
	}
	if err := lifecycle.Cleanup(t.Context()); err != nil {
		t.Fatalf("cleanup after rejected upgrades = %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("relay requests = %d, want only the rejected registration upgrade", got)
	}
}

func TestCleanupStopsAfterUpgradeEvenWhenRegistrationFails(t *testing.T) {
	clock := newSenderRelayTestClock()
	ctx, stop := context.WithCancel(t.Context())
	clock.wait = func(context.Context, time.Duration, <-chan struct{}) error { stop(); return context.Canceled }
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		return SenderConnection{}, errors.New("register acknowledgement lost")
	}}
	lifecycle, err := NewSenderLifecycle(newSenderRelayTestConfig(t, nil, dialer, clock))
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("startup wait = %v, want caller cancellation", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifecycle.Cleanup(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup = %v, want an attempted STOP for possibly delivered registration", err)
	}
}

func TestCleanupKeepsStopAfterLaterUpgradeFailure(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	var attempts atomic.Int32
	dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
		if attempts.Add(1) == 1 {
			return SenderConnection{}, errors.New("register acknowledgement lost")
		}
		failure := &relayv2.RegistrationNotSentError{Cause: errors.New("websocket upgrade refused")}
		stop()
		return SenderConnection{}, failure
	}}
	lifecycle, err := NewSenderLifecycle(newSenderRelayTestConfig(t, nil, dialer, newSenderRelayTestClock()))
	if err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.WaitReady(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("startup wait = %v, want caller cancellation", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("registration attempts = %d, want an upgraded attempt then a failed upgrade", got)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lifecycle.Cleanup(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup = %v, want STOP for the earlier possibly delivered registration", err)
	}
}
