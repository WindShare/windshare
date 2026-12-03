package sendersession

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

var allowSenderPeerSettlement = PeerAdmissionControlFunc(
	func(protocolsession.OperationID, session.LaneIdentity) bool { return true },
)

type blockingLaneAttachSendChannel struct {
	protocolsession.FrameChannel
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (channel *blockingLaneAttachSendChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	channel.once.Do(func() { close(channel.entered) })
	select {
	case <-channel.release:
		return channel.FrameChannel.Send(ctx, frame)
	case <-ctx.Done():
		return framechannel.RejectSend(ctx.Err())
	}
}

func TestLaneGrantHandlerSurvivesControlQueueFullAndRevokesUnsentGrant(t *testing.T) {
	share := id16[catalog.ShareInstance](141)
	authKey := bytes.Repeat([]byte{142}, protocolsession.SessionAuthKeyBytes)
	receiverPrivate, err := ecdh.X25519().GenerateKey(&deterministicReader{next: 143})
	if err != nil {
		t.Fatal(err)
	}
	client, err := protocolsession.NewClientHello(
		share, id16[protocolsession.ReceiverInstanceID](144),
		bytes.Repeat([]byte{145}, protocolsession.HandshakeNonceBytes), receiverPrivate.PublicKey(), authKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := protocolsession.NewClientHelloReplayGuard(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err = replay.AcceptClientHello(client.Encoded(), share, authKey)
	if err != nil {
		t.Fatal(err)
	}
	senderPrivate, err := ecdh.X25519().GenerateKey(&deterministicReader{next: 146})
	if err != nil {
		t.Fatal(err)
	}
	signingKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{147}, ed25519.SeedSize))
	server, err := protocolsession.NewServerHello(
		client, bytes.Repeat([]byte{148}, protocolsession.HandshakeNonceBytes),
		senderPrivate.PublicKey(), 1, signingKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := protocolsession.DeriveSenderSession(senderPrivate, authKey, client, server)
	if err != nil {
		t.Fatal(err)
	}
	receiverToSender := keys.ReceiverToSender()
	senderToReceiver := keys.SenderToReceiver()
	sessionID := keys.ProtocolSessionID()

	rawChannel, peer := newMemoryChannelPair()
	t.Cleanup(func() { _ = peer.Close() })
	blockingChannel := &blockingLaneAttachSendChannel{
		FrameChannel: rawChannel,
		entered:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	producer, consumer, err := observationstream.New[sessionobs.ProtocolObservation](128)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := sessioncore.New(sessioncore.Config{
		Share: share, Role: protocolsession.RoleSender, Keys: keys, LaneID: 1, Channel: blockingChannel,
		Random: &deterministicReader{next: 149}, Validator: permissiveInboundAuthenticator(),
		ProtocolObservations: producer,
	})
	if err != nil {
		keys.Destroy()
		t.Fatal(err)
	}
	t.Cleanup(wire.Close)

	// MaxPendingGrants=1 proves the unsent grant is revoked rather than leaked:
	// if it leaked, the second grant request below would fail with ErrLaneGrantBudget.
	registry, err := protocolsession.NewLaneRegistry(protocolsession.LaneRegistryConfig{
		ShareInstance: share, ProtocolSessionID: sessionID,
		ReceiverToSender: receiverToSender, SenderSigningKey: signingKey,
		InitialLaneID: 1, MaxPendingGrants: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(registry.Close)

	outbound := sessioncore.NewResponses(wire, sessioncore.ResponseConfig{})
	laneHandler := newLaneGrantHandler(registry, outbound, &deterministicReader{next: 150})
	if err := wire.RegisterHandler(protocolsession.MessageLaneAttach, laneHandler); err != nil {
		t.Fatal(err)
	}
	wire.Start(sessioncore.Component{
		Source: sessioncore.RuntimeFailureSourceLaneAdmission,
		Run:    laneHandler.Run,
	})

	peerPathBody, err := protocolsession.EncodePeerPathControl(protocolsession.PeerPathControl{
		PeerPathID: [16]byte{1}, NetworkGenerationID: [16]byte{2},
		ControlSequence: 1, Kind: protocolsession.PeerPathDemand,
		ValidFor: time.Minute, HoldFor: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Park the sole lane writer in Send, then fill the urgent reserve so the next
	// urgent send fails immediately with ErrControlQueueFull.
	blockerCtx, cancelBlockers := context.WithCancel(context.Background())
	var blockerWG sync.WaitGroup
	blockerWG.Go(func() {
		_ = outbound.SendSessionControl(blockerCtx, protocolsession.MessagePeerPathControl, peerPathBody)
	})
	select {
	case <-blockingChannel.entered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for lane writer to block on transport")
	}

	queueFull := make(chan struct{}, 1)
	for range protocolsession.UrgentControlQueueFrameLimit + 1 {
		blockerWG.Go(func() {
			sendErr := outbound.SendSessionControl(blockerCtx, protocolsession.MessagePeerPathControl, peerPathBody)
			if errors.Is(sendErr, protocolsession.ErrControlQueueFull) {
				select {
				case queueFull <- struct{}{}:
				default:
				}
			}
		})
	}
	select {
	case <-queueFull:
	case <-time.After(time.Second):
		t.Fatal("timed out filling urgent control reserve")
	}

	sealer, err := protocolsession.NewEnvelopeSealer(
		receiverToSender,
		protocolsession.EnvelopeBinding{
			ShareInstance: share, ProtocolSessionID: sessionID,
			LaneID: 1, LaneEpoch: 0, Direction: protocolsession.DirectionReceiverToSender,
		},
		&deterministicReader{next: 151},
	)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := protocolsession.NewEnvelopeOpener(
		senderToReceiver,
		protocolsession.EnvelopeBinding{
			ShareInstance: share, ProtocolSessionID: sessionID,
			LaneID: 1, LaneEpoch: 0, Direction: protocolsession.DirectionSenderToReceiver,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	sendGrantRequest := func(id protocolsession.OperationID) {
		t.Helper()
		reqBody, encErr := protocolsession.EncodeLaneAttachRequest(0)
		if encErr != nil {
			t.Fatal(encErr)
		}
		msg, msgErr := protocolsession.NewMessage(protocolsession.MessageLaneAttach, &id, reqBody)
		if msgErr != nil {
			t.Fatal(msgErr)
		}
		plaintext, plainErr := protocolsession.EncodeMessage(msg)
		if plainErr != nil {
			t.Fatal(plainErr)
		}
		sealed, sealErr := sealer.Seal(plaintext)
		if sealErr != nil {
			t.Fatal(sealErr)
		}
		if sendErr := peer.Send(context.Background(), framechannel.Frame(sealed.Frame)); sendErr != nil {
			t.Fatal(sendErr)
		}
	}

	// First grant request arrives while urgent reserve is full. It must fail
	// cleanly without terminating the protocol session or leaking the grant.
	sendGrantRequest(protocolsession.OperationID(1))
	deadline := time.After(2 * time.Second)
	for {
		select {
		case obs := <-consumer:
			if sendObs, ok := obs.(sessionobs.ResponseSendObserved); ok &&
				sendObs.ResponseKind() == protocolsession.MessageLaneAttach &&
				sendObs.Status() == sessionobs.SendStatusNotSent {
				goto observedNotSent
			}
		case <-deadline:
			t.Fatal("timed out waiting for not_sent observation on lane_attach")
		}
	}
observedNotSent:
	if err := wire.Lifetime().Err(); err != nil {
		t.Fatalf("protocol session terminated on transient lane_attach ErrControlQueueFull: lifetime=%v runtimeErr=%v", err, wire.Err())
	}

	// Release blocked sends, drain any delivered PeerPathControl frames, and
	// confirm a follow-up grant succeeds (proving both handler survival and grant revocation).
	cancelBlockers()
	close(blockingChannel.release)
	blockerWG.Wait()

	sendGrantRequest(protocolsession.OperationID(2))
	followUpDeadline := time.After(2 * time.Second)
	for {
		select {
		case frame := <-peer.Recv():
			opened, openErr := opener.Open(frame)
			if openErr != nil {
				t.Fatal(openErr)
			}
			msg, decErr := protocolsession.DecodeMessage(opened.Plaintext)
			if decErr != nil {
				t.Fatal(decErr)
			}
			if msg.Kind() != protocolsession.MessageLaneAttach {
				continue
			}
			opID, ok := msg.OperationID()
			if !ok || opID != protocolsession.OperationID(2) {
				t.Fatalf("unexpected lane_attach response opID=%d ok=%t, want 2", opID, ok)
			}
			return
		case <-followUpDeadline:
			t.Fatal("timed out waiting for follow-up lane_attach grant after queue drained")
		}
	}
}
