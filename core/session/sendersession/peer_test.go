package sendersession

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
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

type peerRetireTestContinuationContract struct{}

func (peerRetireTestContinuationContract) MaximumContinuations() int { return 8 }
func (peerRetireTestContinuationContract) OperationContinuationScope() protocolsession.OperationContinuationScope {
	return protocolsession.OperationContinuationScope{1}
}
func (peerRetireTestContinuationContract) ClassifyOperationContinuation(
	kind protocolsession.MessageKind,
	body []byte,
) ([32]byte, bool, error) {
	if kind != protocolsession.MessagePeerCandidate {
		return [32]byte{}, false, nil
	}
	return sha256.Sum256(body), true, nil
}

type peerRetireTestFactory struct {
	session chan PeerSession
	offers  chan protocolsession.Operation
}

func (f *peerRetireTestFactory) BeginOperationContinuation(
	kind protocolsession.MessageKind,
	_ []byte,
) (protocolsession.OperationContinuationContract, bool, error) {
	if kind != protocolsession.MessagePeerOffer {
		return nil, false, nil
	}
	return peerRetireTestContinuationContract{}, true, nil
}

func (f *peerRetireTestFactory) ClassifyUnboundOperationContinuation(
	kind protocolsession.MessageKind,
	_ []byte,
) (protocolsession.OperationContinuationScope, bool, error) {
	if kind != protocolsession.MessagePeerCandidate {
		return protocolsession.OperationContinuationScope{}, false, nil
	}
	return (peerRetireTestContinuationContract{}).OperationContinuationScope(), true, nil
}

func (*peerRetireTestFactory) ValidateSenderControl(
	protocolsession.MessageKind,
	protocolsession.OperationID,
	[]byte,
) error {
	return nil
}

func (f *peerRetireTestFactory) NewSenderPeerHandler(peer PeerSession) (PeerHandler, error) {
	f.session <- peer
	return &peerRetireTestHandler{peer: peer, offers: f.offers}, nil
}

type peerRetireTestHandler struct {
	peer   PeerSession
	offers chan protocolsession.Operation
}

func (h *peerRetireTestHandler) HandleMessage(
	ctx context.Context,
	op protocolsession.Operation,
	message protocolsession.Message,
) error {
	if message.Kind() == protocolsession.MessagePeerOffer {
		if _, err := h.peer.SendPeerControl(ctx, op, protocolsession.MessagePeerAnswer, []byte{0xa0}); err != nil {
			return err
		}
		h.offers <- op
	}
	return nil
}

func (*peerRetireTestHandler) Cancel(context.Context, protocolsession.Operation) error { return nil }
func (*peerRetireTestHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (*peerRetireTestHandler) Run(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
func (*peerRetireTestHandler) Close()                        {}

func TestSenderRetirePeerOperationUnblocksMaxActiveCatalogAndContentWithoutCancel(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)
	peerFactory := &peerRetireTestFactory{
		session: make(chan PeerSession, 1),
		offers:  make(chan protocolsession.Operation, 2),
	}
	fixture.senderFactory.operationLimits = protocolsession.OperationLimits{
		MaxActive:           1,
		MaxRecentTombstones: 8,
	}
	fixture.senderFactory.peers = peerFactory
	fixture.receiverConfig.PeerControls = peerFactory
	var err error
	fixture.receiverFactory, err = receiversession.NewFactory(fixture.receiverConfig)
	if err != nil {
		t.Fatal(err)
	}

	senderRuntime, receiverRuntime := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer receiverRuntime.Close()
	defer senderRuntime.Close()

	peerSession := <-peerFactory.session
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Receiver opens a peer_offer and receives non-terminal peer_answer, then
	// intentionally omits CANCEL (simulating lost best-effort cancellation).
	peerOp, err := receiverRuntime.OpenPeerOperation(ctx, []byte{0xa0})
	if err != nil {
		t.Fatalf("open peer offer: %v", err)
	}
	result := peerOp.Receive(ctx)
	if control, ok := result.Control(); !ok || control.Kind() != protocolsession.MessagePeerAnswer {
		t.Fatalf("peer receive = %+v, want peer_answer", result)
	}
	offerOp := <-peerFactory.offers

	if !peerSession.RetirePeerOperation(offerOp) {
		t.Fatal("RetirePeerOperation did not release active peer_offer slot")
	}
	if peerSession.RetirePeerOperation(offerOp) {
		t.Fatal("second RetirePeerOperation was not idempotent")
	}

	// Without any wire CANCEL, the sole MaxActive=1 slot must now admit catalog
	// and content operations on the same session.
	dir, err := receiverRuntime.Catalog().LoadDirectory(ctx, fixture.directoryID)
	if err != nil {
		t.Fatalf("LoadDirectory after sender RetirePeerOperation: %v", err)
	}
	if dir.EntryCount() != 1 {
		t.Fatalf("catalog entry count = %d, want 1", dir.EntryCount())
	}
	opened, err := receiverRuntime.OpenRevision(ctx, fixture.fileID)
	if err != nil {
		t.Fatalf("OpenRevision after sender RetirePeerOperation: %v", err)
	}
	output := make([]byte, len(fixture.fileData))
	if err := receiverRuntime.BlockBroker().ReadRange(
		ctx, opened.LeaseID, opened.Descriptor,
		content.Range{Offset: 0, End: uint64(len(output))},
		transfer.RangeSinkFunc(func(_ context.Context, offset uint64, data content.Plaintext) error {
			data.CopyTo(output[offset:])
			return nil
		}),
	); err != nil {
		t.Fatalf("ReadRange after sender RetirePeerOperation: %v", err)
	}
	if !bytes.Equal(output, fixture.fileData) {
		t.Fatal("received file data mismatch")
	}

	// Late receiver RetireAdmitted (CANCEL) must drop harmlessly without faulting the session.
	_ = peerOp.RetireAdmitted()
	if _, err := receiverRuntime.Catalog().LoadDirectory(ctx, fixture.syntheticRoot); err != nil {
		t.Fatalf("LoadDirectory after late RetireAdmitted: %v", err)
	}
}
