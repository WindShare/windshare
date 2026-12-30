package relayset

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type stubLaneChannel struct {
	protocolsession.FrameChannel
	state        framechannel.ChannelState
	capacityWait time.Duration
}

func (c stubLaneChannel) State() framechannel.ChannelState { return c.state }
func (c stubLaneChannel) CapacityWait() time.Duration      { return c.capacityWait }
func (stubLaneChannel) CapacityCleared() bool              { return false }
func (stubLaneChannel) CapacityClearance() <-chan struct{} { return nil }

type laneConnection struct {
	ReceiverConnection
	channel protocolsession.FrameChannel
	err     error
}

func (c laneConnection) Channel() protocolsession.FrameChannel { return c.channel }
func (c laneConnection) Err() error                            { return c.err }

func TestRetiredLaneErrorPreservesConnectionCauseAndCapacityBoundary(t *testing.T) {
	linkFailure := errors.New("link failed")
	const pressure = 15 * time.Second

	for _, test := range []struct {
		name              string
		connection        laneConnection
		want              error
		forbid            error
		wantBandwidthWait bool
	}{
		{
			name:              "link failure wins without capacity wrapping",
			connection:        laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}, err: linkFailure},
			want:              linkFailure,
			wantBandwidthWait: false,
		},
		{
			name:              "session retired returns directly without capacity wrapping",
			connection:        laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}, err: relayv2.ErrSessionRetired},
			want:              relayv2.ErrSessionRetired,
			wantBandwidthWait: false,
		},
		{
			name:              "protocol violation stays terminal without capacity wrapping",
			connection:        laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}, err: relayv2.ErrProtocol},
			want:              relayv2.ErrProtocol,
			wantBandwidthWait: false,
		},
		{
			name:              "causeless closed channel without pressure classifies as ErrClosed not ErrSessionRetired",
			connection:        laneConnection{channel: stubLaneChannel{state: framechannel.Closed}},
			want:              relayv2.ErrClosed,
			forbid:            relayv2.ErrSessionRetired,
			wantBandwidthWait: false,
		},
		{
			name:              "causeless closed channel during pressure wraps ErrClosed in BandwidthWaitError",
			connection:        laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}},
			want:              relayv2.ErrClosed,
			forbid:            relayv2.ErrSessionRetired,
			wantBandwidthWait: true,
		},
		{
			name:       "open channel without error returns nil even with pressure",
			connection: laneConnection{channel: stubLaneChannel{state: framechannel.Open, capacityWait: pressure}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := retiredLaneError(test.connection)
			if test.want == nil {
				if err != nil {
					t.Fatalf("retiredLaneError() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, test.want) {
				t.Fatalf("retiredLaneError() = %v, want %v", err, test.want)
			}
			if test.forbid != nil && errors.Is(err, test.forbid) {
				t.Fatalf("retiredLaneError() = %v, must not match %v", err, test.forbid)
			}
			wait, isBandwidthWait := errors.AsType[*framechannel.BandwidthWaitError](err)
			if isBandwidthWait != test.wantBandwidthWait {
				t.Fatalf("BandwidthWaitError = %v (err=%v), want %v", isBandwidthWait, err, test.wantBandwidthWait)
			}
			if test.wantBandwidthWait && wait.RetryAfter != pressure {
				t.Fatalf("BandwidthWaitError.RetryAfter = %v, want %v", wait.RetryAfter, pressure)
			}
		})
	}
}

func TestRetiredLaneErrorRetryabilityAndBackoffPhase(t *testing.T) {
	const pressure = 15 * time.Second
	clock := &receiverFakeClock{now: time.Unix(100, 0)}
	var retry ReceiverRecoveryObservation
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		Clock:   clock,
		Jitter:  func(delay time.Duration) time.Duration { return delay },
		Observe: func(o ReceiverRecoveryObservation) { retry = o },
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		connection laneConnection
		retryable  bool
		wantPhase  ReceiverRecoveryPhase
	}{
		{
			name:       "session retired under pressure stays fast retry",
			connection: laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}, err: relayv2.ErrSessionRetired},
			retryable:  true,
			wantPhase:  ReceiverRecoveryRetrying,
		},
		{
			name:       "causeless local close without pressure stays fast retry",
			connection: laneConnection{channel: stubLaneChannel{state: framechannel.Closed}},
			retryable:  true,
			wantPhase:  ReceiverRecoveryRetrying,
		},
		{
			name:       "causeless local close during pressure enters bandwidth wait",
			connection: laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}},
			retryable:  true,
			wantPhase:  ReceiverRecoveryWaiting,
		},
		{
			name:       "protocol violation during pressure stays terminal",
			connection: laneConnection{channel: stubLaneChannel{state: framechannel.Closed, capacityWait: pressure}, err: relayv2.ErrProtocol},
			retryable:  false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cause := retiredLaneError(test.connection)
			if got := receiverEndpointRetryable(cause, 1); got != test.retryable {
				t.Fatalf("receiverEndpointRetryable(%v) = %v, want %v", cause, got, test.retryable)
			}
			if !test.retryable {
				return
			}
			recovery.recordFailure(test.name, cause)
			recovery.scheduleEndpointRetry(test.name, recovery.retryPace(clock.Now(), 0), nil)
			if retry.Phase != test.wantPhase {
				t.Fatalf("retry for %v: phase = %q, want %q", cause, retry.Phase, test.wantPhase)
			}
		})
	}
}

type scriptedRelaySocket struct {
	reads  chan []byte
	writes chan []byte
	done   chan struct{}
	once   sync.Once
}

func newScriptedRelaySocket() *scriptedRelaySocket {
	return &scriptedRelaySocket{
		reads:  make(chan []byte, 16),
		writes: make(chan []byte, 16),
		done:   make(chan struct{}),
	}
}

func (s *scriptedRelaySocket) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-s.done:
		return 0, nil, websocket.CloseError{Code: websocket.StatusNormalClosure}
	case frame := <-s.reads:
		return websocket.MessageBinary, bytes.Clone(frame), nil
	}
}

func (s *scriptedRelaySocket) Write(ctx context.Context, _ websocket.MessageType, data []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return io.ErrClosedPipe
	case s.writes <- bytes.Clone(data):
		return nil
	}
}

func (s *scriptedRelaySocket) Close(websocket.StatusCode, string) error {
	return s.CloseNow()
}

func (s *scriptedRelaySocket) CloseNow() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func (*scriptedRelaySocket) SetReadLimit(int64) {}

// TestNativeReceiverConnectionRetiredLaneError verifies the real relayv2 wire
// sequence: SettlementNotice retires the fixed receiver channel before socket
// teardown, and retiredLaneError surfaces ErrSessionRetired without masking it
// behind BandwidthWaitError even if capacity pressure was recently reported.
func TestNativeReceiverConnectionRetiredLaneError(t *testing.T) {
	socket := newScriptedRelaySocket()
	var shareID v2.ShareID
	shareID[0] = 7
	var sessionID v2.RelaySessionID
	sessionID[0] = 3

	delivery, err := (v2.DescriptorDelivery{RelaySessionID: sessionID, Object: []byte("descriptor")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.reads <- delivery

	conn, err := DialReceiver(context.Background(), relayv2.ReceiverConfig{
		RelayBaseURL: "https://relay.example",
		ShareID:      shareID,
		Dial: relayv2.DialOptions{
			SocketDialer: func(context.Context, string, http.Header) (relayv2.BinarySocket, error) {
				return socket, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	capacityWait, err := (v2.CapacityWait{RelaySessionID: sessionID, Direction: 0, Milliseconds: 15_000}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	notice, err := (v2.SettlementNotice{RelaySessionID: sessionID}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.reads <- capacityWait
	socket.reads <- notice

	for range conn.Channel().Recv() {
	}

	pressure, ok := conn.Channel().(framechannel.CapacityPressure)
	if !ok || pressure.CapacityWait() <= 0 {
		t.Fatalf("expected active CapacityWait pressure on native channel before retiredLaneError, ok=%v wait=%v", ok, pressure.CapacityWait())
	}

	got := retiredLaneError(conn)
	if !errors.Is(got, relayv2.ErrSessionRetired) {
		t.Fatalf("retiredLaneError(native) = %v, want %v", got, relayv2.ErrSessionRetired)
	}
	if _, isWait := errors.AsType[*framechannel.BandwidthWaitError](got); isWait {
		t.Fatalf("retiredLaneError(native) wrapped SettlementNotice in BandwidthWaitError: %v", got)
	}

	// Subsequent normal WebSocket close after settlement must keep returning
	// ErrSessionRetired rather than flipping to ErrClosed.
	_ = socket.Close(websocket.StatusNormalClosure, "")
	<-conn.Done()
	afterClose := retiredLaneError(conn)
	if !errors.Is(afterClose, relayv2.ErrSessionRetired) {
		t.Fatalf("retiredLaneError(native after normal socket close) = %v, want %v", afterClose, relayv2.ErrSessionRetired)
	}
	if _, isWait := errors.AsType[*framechannel.BandwidthWaitError](afterClose); isWait {
		t.Fatalf("retiredLaneError(native after normal socket close) wrapped in BandwidthWaitError: %v", afterClose)
	}
}
