package relayset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/sendersession"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type observedReceiverEnd struct {
	*memoryPipeEnd
	closed chan struct{}
	once   sync.Once
}

func (end *observedReceiverEnd) Close() error {
	err := end.memoryPipeEnd.Close()
	end.once.Do(func() { close(end.closed) })
	return err
}

type gatedCandidate struct {
	ReceiverConnection
	hello, release, closed chan struct{}
	sent                   chan error
}

func newGatedCandidate(t *testing.T, sender *liveshare.PreparedSender, factory *sendersession.Factory,
	finish func(*sendersession.Runtime) error,
) gatedCandidate {
	t.Helper()
	endpoint, err := v2.NormalizeRelayEndpoint(sender.Capability().Relays[0])
	if err != nil {
		t.Fatal(err)
	}
	send, recv := newMemoryPipe()
	end := &observedReceiverEnd{memoryPipeEnd: recv, closed: make(chan struct{})}
	gate := gatedCandidate{
		ReceiverConnection: &customChannelReceiverConnection{
			stagedCloseReceiverConnection: &stagedCloseReceiverConnection{
				descriptor: sender.Registration().Descriptor, channel: recv, endpoint: endpoint, done: make(chan struct{}),
			},
			customChannel: end,
		},
		hello: make(chan struct{}), release: make(chan struct{}), closed: end.closed, sent: make(chan error, 1),
	}
	send.armSendGate(gate.hello, gate.release)
	go func() {
		admission, err := factory.AdmitChannel(t.Context(), send)
		if err == nil {
			err = finish(admission.Session)
		}
		gate.sent <- err
	}()
	return gate
}

// Hold publication until the receiver pump has processed the encrypted
// terminal or observed a transport close, independent of scheduler timing.
func (gate gatedCandidate) retireBeforePublication(recovery *ReceiverRecovery, expire func()) error {
	<-gate.hello
	recovery.mu.Lock()
	close(gate.release)
	<-gate.closed
	if expire != nil {
		expire()
	}
	recovery.mu.Unlock()
	return <-gate.sent
}

// Both handshakes have a valid ServerHello in flight. Delay the terminal
// transcript until the other candidate has become the application's session.
func TestReceiverSenderStopOnSupersededHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const first = "http://127.0.0.1:18080"
		const second = "http://127.0.0.1:18081"
		sender, factory := newInMemoryLiveSender(t, first, second)
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		// Keep the already in-flight handshake independent of sibling
		// cancellation, as when the protocol pump starts just before it.
		set := &Receiver{
			ctx: ctx, cancel: cancel, ready: make(chan struct{}),
			config: ReceiverConfig{recovery: recovery, Receiver: liveshare.ReceiverConfig{
				Capacity: testReceiveCapacity(t), Capability: sender.Capability(),
			}},
		}
		defer set.Close()

		late := newGatedCandidate(t, sender, factory, func(rt *sendersession.Runtime) error {
			return rt.Stop(t.Context(), "Sender stopped")
		})
		lateResult := make(chan error, 1)
		go func() { lateResult <- set.admit(ctx, late, &admittedLane{}) }()
		<-late.hello
		winnerSender, winnerEnd := newMemoryPipe()
		admitted := make(chan error, 1)
		go func() {
			_, err := factory.AdmitChannel(ctx, winnerSender)
			admitted <- err
		}()
		winner := &stagedCloseReceiverConnection{
			descriptor: sender.Registration().Descriptor, channel: winnerEnd, done: make(chan struct{}),
		}
		if err := set.admit(ctx, winner, &admittedLane{}); err != nil {
			t.Fatal(err)
		}
		if err := <-admitted; err != nil {
			t.Fatal(err)
		}
		active, _, err := set.WaitReady(ctx)
		if err != nil {
			t.Fatal(err)
		}

		if err := late.retireBeforePublication(recovery, nil); err != nil {
			t.Fatal(err)
		}
		if err := <-lateResult; !session.PeerStopped(err) || !session.PeerStopped(set.SenderStop()) ||
			set.AllRelaysStopped() || !active.Stopping() || ctx.Err() == nil {
			t.Fatalf("loser=%v sender=%v active stopping=%v ctx=%v", err, set.SenderStop(), active.Stopping(), ctx.Err())
		}
	})
}

type senderStopScenario struct {
	name                        string
	connect                     func(*ReceiverRecovery, context.Context, ReceiverConfig) (*Receiver, error)
	sibling, expire, disconnect bool
}

func TestReceiverSenderStopBeforePublication(t *testing.T) {
	for _, tc := range []senderStopScenario{
		{name: "initial", connect: (*ReceiverRecovery).Join},
		{name: "rejoin", connect: (*ReceiverRecovery).Rejoin},
		{name: "replace", connect: (*ReceiverRecovery).Replace},
		{name: "pending relay and directory", connect: (*ReceiverRecovery).Join, sibling: true},
		{name: "waiting deadline during publication", connect: (*ReceiverRecovery).Join, sibling: true, expire: true},
		{name: "transport loss still retries", connect: (*ReceiverRecovery).Join, disconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) { synctest.Test(t, tc.run) })
	}
}

func (tc senderStopScenario) run(t *testing.T) {
	const first = "http://127.0.0.1:18080"
	const second = "http://127.0.0.1:18081"
	const window = 2 * receiverRetryDelay
	urls := []string{first}
	if tc.sibling {
		urls = append(urls, second)
	}
	sender, factory := newInMemoryLiveSender(t, urls...)
	var dials, retries atomic.Int32
	var expireWindow context.CancelFunc
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
		WaitTimeout: window,
		TimeoutContext: func(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
			child, cancel := context.WithTimeout(ctx, limit)
			if limit == window {
				expireWindow = cancel
			}
			return child, cancel
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
		Observe: func(o ReceiverRecoveryObservation) {
			if o.Phase == ReceiverRecoveryRetrying || o.Phase == ReceiverRecoveryWaiting {
				retries.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gate := newGatedCandidate(t, sender, factory, func(rt *sendersession.Runtime) error {
		if tc.disconnect {
			rt.Close()
			return nil
		}
		return factory.Stop(t.Context(), "Sender stopped")
	})
	dialing, canceled := make(chan struct{}), make(chan struct{})
	config := ReceiverConfig{
		Receiver: liveshare.ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: sender.Capability()},
		Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if cfg.RelayBaseURL == second {
				close(dialing)
				<-ctx.Done()
				close(canceled)
				return nil, ctx.Err()
			}
			if dials.Add(1) > 1 {
				return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
			}
			return gate, nil
		},
	}
	if tc.sibling {
		config.Discovery = func() ([]string, *PendingDiscovery) {
			return nil, &PendingDiscovery{Refresh: func(ctx context.Context, _ <-chan struct{}) error {
				<-ctx.Done()
				return ctx.Err()
			}}
		}
	}
	joined := make(chan error, 1)
	start := time.Now()
	go func() {
		set, err := tc.connect(recovery, t.Context(), config)
		set.Close()
		joined <- err
	}()
	if tc.sibling {
		<-dialing
	}
	var expire func()
	if tc.expire {
		expire = func() {
			expireWindow()
			<-canceled
		}
	}
	if err := gate.retireBeforePublication(recovery, expire); err != nil {
		t.Fatal(err)
	}
	err = <-joined
	if tc.disconnect {
		if !errors.Is(err, ErrReceiverUnavailable) || session.PeerStopped(err) || dials.Load() != 2 {
			t.Fatalf("transport loss: attempts=%d err=%v", dials.Load(), err)
		}
		return
	}
	if !session.PeerStopped(err) || errors.Is(err, ErrReceiverShareStopped) ||
		errors.Is(err, ErrReceiverUnavailable) || errors.Is(err, ErrReceiverWaitExpired) ||
		dials.Load() != 1 || retries.Load() != 0 || time.Since(start) != 0 {
		t.Fatalf("attempts=%d retries=%d elapsed=%v err=%v", dials.Load(), retries.Load(), time.Since(start), err)
	}
	if _, err := recovery.Replace(t.Context(), config); !session.PeerStopped(err) || dials.Load() != 1 {
		t.Fatalf("replacement after sender stop: attempts=%d err=%v", dials.Load(), err)
	}
}
