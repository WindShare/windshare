package sendersession

import (
	"context"
	"errors"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"sync"
	"testing"
	"time"
)

func TestSenderRuntimeLifecycleEmitsOneExplicitTerminalRoot(t *testing.T) {
	for _, test := range []struct {
		name       string
		terminate  func(*Runtime) error
		trigger    sessionobs.SenderSessionTerminalTrigger
		provenance sessionobs.SenderSessionTerminalProvenance
	}{
		{
			name: "graceful stop",
			terminate: func(runtime *Runtime) error {
				if err := runtime.BeginStop(context.Background(), "test stop"); err != nil {
					return err
				}
				return runtime.WaitStopped(context.Background())
			},
			trigger:    sessionobs.SenderSessionTerminalTriggerGracefulStop,
			provenance: sessionobs.SenderSessionTerminalProvenanceNormalStop,
		},
		{
			name: "forced close",
			terminate: func(runtime *Runtime) error {
				runtime.BeginClose()
				runtime.WaitClosed()
				return nil
			},
			trigger:    sessionobs.SenderSessionTerminalTriggerForcedClose,
			provenance: sessionobs.SenderSessionTerminalProvenanceCallerStop,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newVerticalFixture(t)
			observed := make(chan sessionobs.SenderSessionTerminated, 2)
			fixture.senderFactory.terminalObserver = newSenderTerminalObservers(
				nil,
				sessionobs.SenderSessionTerminalObserverFunc(func(event sessionobs.SenderSessionTerminated) {
					observed <- event
				}),
			)
			sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
			t.Cleanup(receiver.Close)
			t.Cleanup(sender.Close)

			if err := test.terminate(sender); err != nil {
				t.Fatalf("terminate sender: %v", err)
			}
			event := awaitSenderSessionTermination(t, observed)
			assertSenderSessionTermination(
				t,
				event,
				sender.ProtocolSessionID(),
				test.trigger,
				test.provenance,
			)
			assertNoSenderSessionTermination(t, observed)
		})
	}
}

func awaitSenderSessionTermination(
	t *testing.T,
	observed <-chan sessionobs.SenderSessionTerminated,
) sessionobs.SenderSessionTerminated {
	t.Helper()
	select {
	case event := <-observed:
		return event
	case <-time.After(time.Second):
		t.Fatal("sender session terminal root was not observed")
		return sessionobs.SenderSessionTerminated{}
	}
}

func assertNoSenderSessionTermination(
	t *testing.T,
	observed <-chan sessionobs.SenderSessionTerminated,
) {
	t.Helper()
	select {
	case event := <-observed:
		t.Fatalf("unexpected additional sender session terminal root: %+v", event)
	default:
	}
}

func assertSenderSessionTermination(
	t *testing.T,
	event sessionobs.SenderSessionTerminated,
	sessionID protocolsession.ProtocolSessionID,
	trigger sessionobs.SenderSessionTerminalTrigger,
	provenance sessionobs.SenderSessionTerminalProvenance,
) {
	t.Helper()
	if !event.Valid() || event.ProtocolSessionID != sessionID ||
		event.Trigger != trigger || event.Provenance != provenance {
		t.Fatalf(
			"sender session terminal=%+v, want session=%v trigger=%q provenance=%q",
			event,
			sessionID,
			trigger,
			provenance,
		)
	}
}

type contextTerminalGateChannel struct {
	protocolsession.FrameChannel
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (channel *contextTerminalGateChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	channel.once.Do(func() { close(channel.entered) })
	select {
	case <-ctx.Done():
		return framechannel.RejectSend(ctx.Err())
	case <-channel.release:
		return channel.FrameChannel.SendTerminal(ctx, frame)
	}
}

func TestSenderGracefulStopSurvivesConcurrentFailureAndLaneAttach(t *testing.T) {
	t.Run("concurrent failure does not abort terminal fanout or pollute WaitStopped", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		observed := make(chan sessionobs.SenderSessionTerminated, 2)
		fixture.senderFactory.terminalObserver = newSenderTerminalObservers(
			nil,
			sessionobs.SenderSessionTerminalObserverFunc(func(event sessionobs.SenderSessionTerminated) {
				observed <- event
			}),
		)
		baseSenderChannel, receiverChannel := newMemoryChannelPair()
		gate := &contextTerminalGateChannel{
			FrameChannel: baseSenderChannel,
			entered:      make(chan struct{}),
			release:      make(chan struct{}),
		}
		accepted := make(chan struct {
			runtime *Runtime
			err     error
		}, 1)
		go func() {
			runtime, err := fixture.senderFactory.Accept(context.Background(), gate)
			accepted <- struct {
				runtime *Runtime
				err     error
			}{runtime: runtime, err: err}
		}()
		receiver, err := fixture.receiverFactory.Connect(context.Background(), receiverChannel, transferlanes.RouteRelay)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		acceptedResult := <-accepted
		if acceptedResult.err != nil {
			t.Fatal(acceptedResult.err)
		}
		sender := acceptedResult.runtime
		defer sender.Close()

		if err := sender.BeginStop(context.Background(), "graceful stop"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-gate.entered:
		case <-time.After(time.Second):
			t.Fatal("sender did not enter terminal delivery")
		}

		// Losing failures during graceful fanout must neither cancel lane.ctx
		// nor pollute Runtime.Err() / WaitStopped().
		sender.core.Fail(errors.New("concurrent component failure"))
		sender.core.FailProtocol(errors.New("concurrent protocol fault"))
		if sender.Lifetime().Err() != nil {
			t.Fatalf("losing failure canceled graceful stop lifetime: %v", sender.Lifetime().Err())
		}

		close(gate.release)
		if err := sender.WaitStopped(context.Background()); err != nil {
			t.Fatalf("WaitStopped() = %v, want nil", err)
		}
		if sender.Err() != nil {
			t.Fatalf("sender.Err() = %v, want nil", sender.Err())
		}
		select {
		case <-receiver.Lifetime().Done():
		case <-time.After(time.Second):
			t.Fatal("receiver did not observe sender terminal frame")
		}
		if !session.PeerStopped(receiver.Err()) {
			t.Fatalf("receiver.Err() = %v, want PeerStopped", receiver.Err())
		}
		event := awaitSenderSessionTermination(t, observed)
		assertSenderSessionTermination(
			t, event, sender.ProtocolSessionID(),
			sessionobs.SenderSessionTerminalTriggerGracefulStop,
			sessionobs.SenderSessionTerminalProvenanceNormalStop,
		)
		assertNoSenderSessionTermination(t, observed)
	})

	t.Run("lane grant handler suppresses ErrLaneStopping during graceful stop", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
		defer receiver.Close()
		defer sender.Close()

		sender.lanesRegistry.Stop()
		opID := protocolsession.OperationID(91)
		body, err := protocolsession.EncodeLaneAttachRequest(0)
		if err != nil {
			t.Fatal(err)
		}
		msg, err := protocolsession.NewMessage(protocolsession.MessageLaneAttach, &opID, body)
		if err != nil {
			t.Fatal(err)
		}
		handler := newLaneGrantHandler(sender.lanesRegistry, &sessioncore.Responses{}, &deterministicReader{next: 7})
		if err := handler.process(context.Background(), senderIngressOperation(t, msg), msg); err != nil {
			t.Fatalf("laneGrantHandler.process after registry stop = %v, want nil", err)
		}
	})

	t.Run("WaitStopped surfaces local cleanup failure without polluting Runtime.Err", func(t *testing.T) {
		fixture := newVerticalFixture(t)
		sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
		defer receiver.Close()

		cleanupFailure := errors.New("content service close failed")
		if err := sender.core.AddFinalizer(func() {
			sender.recordCleanupError(cleanupFailure)
		}); err != nil {
			t.Fatal(err)
		}
		if err := sender.Stop(context.Background(), "graceful stop"); !errors.Is(err, cleanupFailure) {
			t.Fatalf("Stop() = %v, want %v", err, cleanupFailure)
		}
		if sender.Err() != nil {
			t.Fatalf("sender.Err() = %v, want nil (cleanup error must remain separate)", sender.Err())
		}
	})
}
