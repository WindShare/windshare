package relayset

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestSenderControlsIsolateRelaysAndOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var controls SenderControls
		newShare := func(url string) *SenderLifecycle {
			config := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, nil, nil)
			config.Candidate.PublicURL = url
			config.Controls = &controls
			sender, err := NewSenderLifecycle(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sender.StopRecovery)
			return sender
		}
		first := newShare("https://relay.example")
		alias := newShare("wss://RELAY.example:443/?region=one")
		other := newShare("https://other.example")
		take := func(s *SenderLifecycle, op controlOperation) func() {
			release, err := s.acquireControl(t.Context(), op)
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		held := make([]func(), concurrentControlsPerOperation)
		for i := range held {
			held[i] = take(first, stopControl)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- alias.Cleanup(ctx) }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("alias escaped the relay's STOP window")
		}
		take(other, stopControl)()
		take(alias, resumeControl)()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel queued cleanup: %v", err)
		}
		for _, release := range held {
			release()
		}
		if len(controls.windows) != 0 {
			t.Fatal("canceled waiter retained a control window")
		}
	})
}

func TestResumeWaitsForSharedCapacityBeforeDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return NewSenderConnection(&senderRelayTestEndpoint{}), nil
		}}
		config := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, dialer, nil)
		config.Controls = &SenderControls{}
		sender, err := NewSenderLifecycle(config)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.StopRecovery()
		held := make([]func(), concurrentControlsPerOperation)
		for i := range held {
			held[i], err = sender.acquireControl(t.Context(), resumeControl)
			if err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() { done <- sender.recover(t.Context()) }()
		synctest.Wait()
		if calls, _ := dialer.Snapshot(); len(calls) != 0 {
			t.Fatal("RESUME dialed before a slot was available")
		}
		// Queue time belongs to the caller, not the per-dial timeout.
		time.Sleep(senderRelayAttemptTimeout)
		for _, release := range held {
			release()
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		calls, deadlines := dialer.Snapshot()
		if len(calls) != 1 || calls[0].Init.Mode != v2.RegistrationResume || time.Until(deadlines[0]) != senderRelayAttemptTimeout {
			t.Fatalf("queued recovery did not get a full RESUME attempt: calls=%d deadlines=%v", len(calls), deadlines)
		}
		if len(config.Controls.windows) != 0 {
			t.Fatal("completed recovery retained a control window")
		}
	})
}

func TestStopRetriesCapacityWithSameTransaction(t *testing.T) {
	clock := newSenderRelayTestClock()
	var requests atomic.Int32
	ids := make(chan v2.StopID, maxStopAttempts)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Origin") != "https://share.example" {
			t.Error("STOP changed its dial authority")
		}
		attempt := requests.Add(1)
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"share.example"}})
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		ctx := r.Context()
		_, frame, err := socket.Read(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		init, err := v2.ParseStopInit(frame)
		if err != nil {
			t.Error(err)
			return
		}
		ids <- init.StopID
		if attempt == 2 {
			refusal, err := (v2.ErrorFrame{Code: v2.ErrorAdmission, RetryAfter: 350 * time.Millisecond}).MarshalBinary()
			if err != nil {
				t.Error(err)
				return
			}
			if err := socket.Write(ctx, websocket.MessageBinary, refusal); err != nil {
				t.Error(err)
			}
			return
		}
		challenge := v2.Challenge{Purpose: v2.ChallengeStop, ExpiresAtUnixSeconds: uint64(time.Now().Add(time.Minute).Unix())}
		challenge.ID[0], challenge.Nonce[0] = 1, 2
		encoded, err := challenge.MarshalBinary()
		if err != nil {
			t.Error(err)
			return
		}
		if err := socket.Write(ctx, websocket.MessageBinary, encoded); err != nil {
			t.Error(err)
			return
		}
		if _, _, err := socket.Read(ctx); err != nil {
			t.Error(err)
			return
		}
		stopped, err := (v2.Stopped{StopID: init.StopID}).MarshalBinary()
		if err != nil {
			t.Error(err)
			return
		}
		if err := socket.Write(ctx, websocket.MessageBinary, stopped); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	initial := &senderRelayTestEndpoint{}
	config := newSenderRelayTestConfig(t, initial, nil, clock)
	config.Candidate = Candidate{PublicURL: server.URL, Authorization: StaticKey("register-only")}
	config.Origin = "https://share.example"
	config.Controls = &SenderControls{}
	clock.wait = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) error {
		if len(config.Controls.windows) != 0 {
			t.Error("STOP held capacity during backoff")
		}
		return ctx.Err()
	}
	sender, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := sender.Cleanup(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 3 || len(ids) != 2 || <-ids != sender.stopID || <-ids != sender.stopID || initial.closeCalls.Load() != 1 {
		t.Fatalf("STOP transaction changed or repeated: requests=%d closes=%d", requests.Load(), initial.closeCalls.Load())
	}
	if got := clock.Waits(); !slices.Equal(got, []time.Duration{senderRelayRetryInitial, 350 * time.Millisecond}) {
		t.Fatalf("backoff %v", got)
	}
}

func TestStopCapacityRetriesAreBounded(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	clock := newSenderRelayTestClock()
	config := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, nil, clock)
	config.Candidate.PublicURL = server.URL
	sender, err := NewSenderLifecycle(config)
	if err != nil {
		t.Fatal(err)
	}
	err = sender.Cleanup(t.Context())
	if refused, ok := errors.AsType[*relayv2.WebSocketDialError](err); !ok || refused.StatusCode != http.StatusTooManyRequests || requests.Load() != maxStopAttempts || len(clock.Waits()) != maxStopAttempts-1 {
		t.Fatalf("attempts=%d delays=%v err=%v", requests.Load(), clock.Waits(), err)
	}
}
