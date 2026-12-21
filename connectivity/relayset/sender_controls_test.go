package relayset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

func TestStopsBorrowIdleCapacityAndRespectRelayIdentity(t *testing.T) {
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
		take := func(s *SenderLifecycle) func() {
			release, err := s.acquireStop(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		held := make([]func(), controlCapacity)
		for i := range held {
			held[i] = take(first)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- alias.Cleanup(ctx) }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("alias escaped the relay's STOP window")
		}
		take(other)()
		if _, changed := controls.tryResume(alias.relay); changed == nil {
			t.Fatal("a reconnect escaped the shared budget")
		}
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

func TestQueuedStopTimeoutIdentifiesWithdrawalAndReleasesPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(previous)

		cfg := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, nil, nil)
		cfg.Controls = &SenderControls{}
		sender, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		held := occupyResumes(t, sender)
		stop, err := sender.acquireStop(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		const budget = 15 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		if err := sender.Cleanup(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("queued STOP: %v", err)
		}
		held[0]()
		release, _ := cfg.Controls.tryResume(sender.relay)
		if release == nil {
			t.Fatal("expired STOP blocked a subsequent resume")
		}
		release()
		for _, release := range held[1:] {
			release()
		}
		var event struct {
			Name  string           `json:"msg"`
			Stop  v2.StopID        `json:"stop_id"`
			Share v2.ShareInstance `json:"share_instance_id"`
			Relay v2.RelayIdentity `json:"relay"`
			Wait  time.Duration    `json:"wait"`
		}
		if err := json.Unmarshal(logs.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		if event.Name != "relay_stop_queue_timeout" || event.Stop != sender.stopID ||
			event.Share != cfg.Fresh.ShareInstance || event.Relay != sender.relay || event.Wait != budget {
			t.Fatalf("unexpected timeout record: %+v", event)
		}
	})
}

func TestSlowWithdrawalsFitTerminalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			shares    = 7
			handshake = 5300 * time.Millisecond
			budget    = 15 * time.Second
		)
		cfg := newSenderRelayTestConfig(t, nil, nil, nil)
		cfg.Controls = &SenderControls{}
		s, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.StopRecovery()
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		start := time.Now()
		done := make(chan error, shares)
		for range shares {
			go func() {
				release, err := s.acquireStop(ctx)
				if err == nil {
					err = s.config.Clock.Wait(ctx, handshake, nil)
					release()
				}
				done <- err
			}()
		}
		for range shares {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(start); elapsed != 2*handshake {
			t.Fatalf("seven withdrawals took %s", elapsed)
		}
	})
}

func occupyResumes(t *testing.T, sender *SenderLifecycle) []func() {
	t.Helper()
	held := make([]func(), resumeCapacity)
	for i := range held {
		release, changed := sender.config.Controls.tryResume(sender.relay)
		if changed != nil {
			t.Fatal("unused resume capacity")
		}
		held[i] = release
	}
	return held
}

func TestQueuedStopPrecedesReconnectingShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := newSenderRelayTestConfig(t, nil, nil, nil)
		config.Controls = &SenderControls{}
		s, err := NewSenderLifecycle(config)
		if err != nil {
			t.Fatal(err)
		}
		defer s.StopRecovery()
		held := occupyResumes(t, s)
		stop, err := s.acquireStop(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pending := make(chan dialAdmission, 1)
		go func() { lease, _ := s.acquireResume(t.Context()); pending <- lease }()
		synctest.Wait()
		nextStop := make(chan func(), 1)
		go func() { release, _ := s.acquireStop(t.Context()); nextStop <- release }()
		synctest.Wait()
		held[0]()
		synctest.Wait()
		if len(nextStop) != 1 || len(pending) != 0 {
			t.Fatal("a reconnect overtook a queued withdrawal")
		}
		stop()
		lease := <-pending
		lease.releaseControl()
		(<-nextStop)()
		for _, release := range held[1:] {
			release()
		}
		if len(config.Controls.windows) != 0 {
			t.Fatal("stale control window")
		}
	})
}

func TestResumeQueueRechecksSharedCooldownWithoutHoldingPermits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := admissionFixture()
		var retryAt time.Time
		a := NewNetworkAdmissions(plan, nil, func(string) time.Time { return retryAt })
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return blockingTestConnection(), nil
		}}
		cfg := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, dialer, nil)
		cfg.Candidate.PublicURL = plan.Network[0].URL
		cfg.Controls = &SenderControls{}
		cfg.Attempts = a.Control(plan.Network[0].URL)
		started := make(chan time.Time, 2)
		cfg.ObserveAttempt = func(event Attempt) {
			if event.State == AttemptStarted {
				started <- time.Now()
			}
		}
		s, err := NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.StopRecovery()
		held := occupyResumes(t, s)
		done := make(chan error, 1)
		go func() { done <- s.recover(t.Context()) }()
		synctest.Wait()
		networkOccupied := func() bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.inflight != 0 || a.states[0].eligible
		}
		if networkOccupied() || len(started) > 0 {
			t.Fatal("queued resume occupied network admission or reported a dial")
		}
		retryAt = time.Now().Add(30 * time.Second)
		time.Sleep(time.Second)
		for _, release := range held {
			release()
		}
		synctest.Wait()
		cfg.Controls.mu.Lock()
		occupied := len(cfg.Controls.windows) != 0
		cfg.Controls.mu.Unlock()
		if occupied || len(started) > 0 || networkOccupied() {
			t.Fatal("cooldown consumed a control slot or dialed early")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(started) != 1 {
			t.Fatalf("got %d dial starts", len(started))
		}
		if at := <-started; !at.Equal(retryAt) {
			t.Fatalf("attempt start %v, want %v", at, retryAt)
		}
	})
}

func TestResumePublishesCooldownBeforeWakingQueuedShares(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const retry = 30 * time.Second
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dialer := &senderRelayTestDialer{dial: func(context.Context, relayv2.SenderConfig) (SenderConnection, error) {
			return SenderConnection{}, &relayv2.RegistrationNotSentError{
				Cause: &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable, RetryAfter: retry},
			}
		}}
		cfg := newSenderRelayTestConfig(t, &senderRelayTestEndpoint{}, dialer, nil)
		cfg.Controls = &SenderControls{}
		var waiter <-chan struct{}
		var s *SenderLifecycle
		cfg.ObserveAttempt = func(a Attempt) {
			switch a.State {
			case AttemptStarted:
				_, waiter = cfg.Controls.tryResume(s.relay)
				if waiter == nil {
					t.Fatal("missing queued sibling")
				}
			case AttemptFailed:
				if time.Until(a.ServerRetryAt) != retry {
					t.Fatal("missing resume cooldown")
				}
				select {
				case <-waiter:
					t.Fatal("sibling woke before cooldown publication")
				default:
				}
				cancel()
			}
		}
		var err error
		s, err = NewSenderLifecycle(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.StopRecovery()
		held := occupyResumes(t, s)
		held[0]()
		if err := s.recover(ctx); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		select {
		case <-waiter:
		default:
			t.Fatal("retry sleep retained the control slot")
		}
		for _, release := range held[1:] {
			release()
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
		held := occupyResumes(t, sender)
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
