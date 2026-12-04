package sendersession

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type inertSenderPeerHandler struct{}

func (inertSenderPeerHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}

func (inertSenderPeerHandler) Cancel(context.Context, protocolsession.Operation) error {
	return nil
}

func (inertSenderPeerHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}

func (inertSenderPeerHandler) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (inertSenderPeerHandler) Close() {}

func inertSenderPeerFactory() PeerHandlerFactory {
	return PeerHandlerFactoryFunc(func(PeerSession) (PeerHandler, error) {
		return inertSenderPeerHandler{}, nil
	})
}

type orderedPeerLifecycleHandler struct {
	mu      *sync.Mutex
	events  *[]string
	failRun chan error
	session chan PeerSession
}

func (*orderedPeerLifecycleHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}

func (*orderedPeerLifecycleHandler) Cancel(context.Context, protocolsession.Operation) error {
	return nil
}

func (*orderedPeerLifecycleHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}

func (handler *orderedPeerLifecycleHandler) Run(ctx context.Context) error {
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-handler.failRun:
	}
	handler.mu.Lock()
	*handler.events = append(*handler.events, "peer_run_exited")
	handler.mu.Unlock()
	return err
}

func (handler *orderedPeerLifecycleHandler) Close() {
	handler.mu.Lock()
	*handler.events = append(*handler.events, "peer_handler_closed")
	handler.mu.Unlock()
}

type observedCloseChannel struct {
	protocolsession.FrameChannel
	once     sync.Once
	onClosed func()
}

func (channel *observedCloseChannel) Close() error {
	err := channel.FrameChannel.Close()
	channel.once.Do(channel.onClosed)
	return err
}

func TestPeerHandlerCloseRunsAfterAdmittedLaneShutdown(t *testing.T) {
	for _, failPeerRun := range []bool{false, true} {
		name := "runtime close"
		if failPeerRun {
			name = "early peer handler error"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newVerticalFixture(t)
			var mu sync.Mutex
			var events []string
			handler := &orderedPeerLifecycleHandler{
				mu:      &mu,
				events:  &events,
				failRun: make(chan error, 1),
				session: make(chan PeerSession, 1),
			}
			fixture.senderFactory.peers = PeerHandlerFactoryFunc(func(peer PeerSession) (PeerHandler, error) {
				handler.session <- peer
				return handler, nil
			})

			senderRuntime, receiverRuntime := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
			defer receiverRuntime.Close()
			defer senderRuntime.Close()

			peerSession := <-handler.session
			grant, err := receiverRuntime.RequestLane(context.Background(), 0)
			if err != nil {
				t.Fatalf("request lane grant: %v", err)
			}

			rawSenderLane, receiverLane := newMemoryChannelPair()
			defer receiverLane.Close()
			senderLane := &observedCloseChannel{
				FrameChannel: rawSenderLane,
				onClosed: func() {
					mu.Lock()
					events = append(events, "admitted_lane_closed")
					mu.Unlock()
				},
			}

			admitted := make(chan error, 1)
			go func() {
				res, admitErr := peerSession.AdmitPeerChannel(
					context.Background(),
					senderLane,
					PeerAdmissionControlFunc(func(protocolsession.OperationID, session.LaneIdentity) bool { return true }),
				)
				if admitErr == nil && res.LaneAttachment != PeerLaneAttached {
					admitErr = errors.New("peer lane did not attach")
				}
				admitted <- admitErr
			}()
			if _, err := receiverRuntime.AttachLane(context.Background(), grant, receiverLane, transferlanes.RouteDirect); err != nil {
				t.Fatalf("attach receiver lane: %v", err)
			}
			if err := <-admitted; err != nil {
				t.Fatalf("admit sender peer lane: %v", err)
			}

			if failPeerRun {
				handler.failRun <- errors.New("synthetic peer handler failure")
			} else {
				senderRuntime.BeginClose()
			}

			select {
			case <-senderRuntime.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("sender runtime shutdown stalled with admitted peer lane")
			}
			senderRuntime.WaitClosed()

			mu.Lock()
			got := append([]string(nil), events...)
			mu.Unlock()
			if len(got) != 3 || got[2] != "peer_handler_closed" {
				t.Fatalf("shutdown order = %v, want peer_handler_closed strictly last after run exit and lane close", got)
			}
			if failPeerRun {
				want := []string{"peer_run_exited", "admitted_lane_closed", "peer_handler_closed"}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("early error shutdown order = %v, want %v", got, want)
				}
			}
		})
	}
}
