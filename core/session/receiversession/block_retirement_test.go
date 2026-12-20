package receiversession

import (
	"bytes"
	"context"
	"errors"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/internal/sessioncore"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"io"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestBlockRecoveredWhenRetiredCarrierLosesAcceptedFragments(t *testing.T) {
	synctest.Test(t, testBlockRecoveredWhenRetiredCarrierLosesAcceptedFragments)
}

func testBlockRecoveredWhenRetiredCarrierLosesAcceptedFragments(t *testing.T) {
	fixture := newVerticalFixture(t)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()
	opened, err := receiver.OpenRevision(t.Context(), fixture.fileID)
	if err != nil {
		t.Fatal(err)
	}
	_, lostCarrier, _, _ := attachObservedLane(t, fixture.senderFactory, receiver, 0)
	attachObservedLane(t, fixture.senderFactory, receiver, 0)
	initialID, initialEpoch := receiver.LaneIdentity()
	initial := session.LaneIdentity{ID: initialID, Epoch: initialEpoch}
	if !receiver.DetachLane(initial) || !sender.DetachLane(initial) {
		t.Fatal("initial carrier did not detach")
	}
	var lost atomic.Int32
	lostCarrier.gateMu.Lock()
	lostCarrier.loseAndClose = &lost
	lostCarrier.gateMu.Unlock()
	output := make([]byte, len(fixture.fileData))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = receiver.BlockBroker().ReadRange(ctx, opened.LeaseID, opened.Descriptor,
		content.Range{Offset: 0, End: uint64(len(output))},
		transfer.RangeSinkFunc(func(_ context.Context, offset uint64, data content.Plaintext) error {
			data.CopyTo(output[offset:])
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if lost.Load() < 2 {
		t.Fatal("did not exercise accepted loss followed by carrier failure")
	}
	if !bytes.Equal(output, fixture.fileData) {
		t.Fatal("recovery changed authenticated output")
	}
	// Recovery may finish through a rescue before the losing RPC processes its
	// cancellation. Check ownership after runnable cleanup settles, without
	// advancing a timeout or closing the session to revoke leaked authority.
	synctest.Wait()
	trackedRequests(receiver.rpc).mu.Lock()
	calls := len(trackedRequests(receiver.rpc).calls)
	trackedRequests(receiver.rpc).mu.Unlock()
	assertRequestsRetired(t, receiver.rpc)
	records := receiver.assembler.ActiveRecords()
	if calls != 0 || records != 0 {
		t.Fatalf("recovery retained calls=%d records=%d", calls, records)
	}
}

type operationCompleteLossChannel struct {
	*memoryChannel
	receiver           *memoryChannel
	fragmentsToDeliver int32
	armed              atomic.Bool
	sentFrames         atomic.Int32
	deliveredFragments atomic.Int32
	droppedCompletions atomic.Int32
	droppedFrameBytes  atomic.Int32
}

func (channel *operationCompleteLossChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	if !channel.armed.Load() {
		return channel.memoryChannel.Send(ctx, frame)
	}
	if channel.sentFrames.Add(1) <= channel.fragmentsToDeliver {
		channel.deliveredFragments.Add(1)
		return channel.memoryChannel.Send(ctx, frame)
	}
	if channel.droppedCompletions.Add(1) == 1 {
		channel.droppedFrameBytes.Store(int32(len(frame)))
		// Drop the terminal OperationComplete frame after all fragments have been
		// queued to the receiver, close the receiver's carrier, and report success
		// to the sender so it does not migrate the already-accepted completion.
		_ = channel.receiver.Close()
		return nil
	}
	return io.ErrClosedPipe
}

func attachTestLaneChannels(
	t *testing.T,
	factory *sendersession.Factory,
	receiver *Runtime,
	senderChannel protocolsession.FrameChannel,
	receiverChannel protocolsession.FrameChannel,
) session.LaneIdentity {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	grant, err := receiver.RequestLane(ctx, 0)
	if err != nil {
		t.Fatalf("request lane: %v", err)
	}
	senderResult := make(chan struct {
		identity session.LaneIdentity
		err      error
	}, 1)
	go func() {
		identity, attachErr := factory.Attach(ctx, senderChannel)
		senderResult <- struct {
			identity session.LaneIdentity
			err      error
		}{identity: identity, err: attachErr}
	}()
	admission, receiverErr := receiver.AttachLane(ctx, grant, receiverChannel, transferlanes.RouteDirect)
	senderAttached := <-senderResult
	if receiverErr != nil || senderAttached.err != nil {
		t.Fatalf("attach lane: receiver=%v sender=%v", receiverErr, senderAttached.err)
	}
	if admission.Lane != senderAttached.identity {
		t.Fatalf("lane identities differ: receiver=%+v sender=%+v", admission.Lane, senderAttached.identity)
	}
	return admission.Lane
}

func TestBlockRecoveredWhenRetiredCarrierLosesOperationComplete(t *testing.T) {
	synctest.Test(t, testBlockRecoveredWhenRetiredCarrierLosesOperationComplete)
}

func testBlockRecoveredWhenRetiredCarrierLosesOperationComplete(t *testing.T) {
	const blockBytes = 256 << 10
	// A sealed 256 KiB block fragments across 5 MaxFragmentPayloadBytes frames
	// before the separate OperationComplete control frame.
	const expectedFragments = 5
	data := make([]byte, blockBytes)
	for index := range data {
		data[index] = byte(index*31 + 7)
	}
	fixture := newVerticalFixtureWithContent(t, data, blockBytes)
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()
	opened, err := receiver.OpenRevision(t.Context(), fixture.fileID)
	if err != nil {
		t.Fatal(err)
	}

	rawSender, rawReceiver := newMemoryChannelPair()
	lostCarrier := &operationCompleteLossChannel{
		memoryChannel:      rawSender,
		receiver:           rawReceiver,
		fragmentsToDeliver: expectedFragments,
	}
	lostLane := attachTestLaneChannels(t, fixture.senderFactory, receiver, lostCarrier, rawReceiver)
	lostDone, ok := receiver.LaneDone(lostLane)
	if !ok {
		t.Fatal("lost carrier was not registered on receiver")
	}
	attachObservedLane(t, fixture.senderFactory, receiver, 0)
	initialID, initialEpoch := receiver.LaneIdentity()
	initial := session.LaneIdentity{ID: initialID, Epoch: initialEpoch}
	if !receiver.DetachLane(initial) || !sender.DetachLane(initial) {
		t.Fatal("initial carrier did not detach")
	}
	lostCarrier.armed.Store(true)

	output := make([]byte, len(fixture.fileData))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = receiver.BlockBroker().ReadRange(ctx, opened.LeaseID, opened.Descriptor,
		content.Range{Offset: 0, End: uint64(len(output))},
		transfer.RangeSinkFunc(func(_ context.Context, offset uint64, chunk content.Plaintext) error {
			chunk.CopyTo(output[offset:])
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	if lostCarrier.deliveredFragments.Load() != expectedFragments || lostCarrier.droppedCompletions.Load() != 1 {
		t.Fatalf("did not deliver all fragments before dropping completion: delivered=%d dropped=%d",
			lostCarrier.deliveredFragments.Load(), lostCarrier.droppedCompletions.Load())
	}
	if lostCarrier.droppedFrameBytes.Load() >= 256 {
		t.Fatalf("dropped frame size = %d; expected compact OperationComplete control frame", lostCarrier.droppedFrameBytes.Load())
	}
	select {
	case <-lostDone:
	default:
		t.Fatal("lost carrier did not retire after dropping OperationComplete")
	}
	if !bytes.Equal(output, fixture.fileData) {
		t.Fatal("recovery changed authenticated output")
	}
	synctest.Wait()
	trackedRequests(receiver.rpc).mu.Lock()
	calls := len(trackedRequests(receiver.rpc).calls)
	trackedRequests(receiver.rpc).mu.Unlock()
	assertRequestsRetired(t, receiver.rpc)
	records := receiver.assembler.ActiveRecords()
	if calls != 0 || records != 0 {
		t.Fatalf("recovery retained calls=%d records=%d", calls, records)
	}
}

func TestMissingBlockCompletionRequiresAuthenticatedCarrierMigration(t *testing.T) {
	for _, test := range []struct {
		name      string
		migrated  bool
		count     uint32
		wantRetry bool
	}{
		{"same carrier", false, 1, false},
		{"migrated carrier", true, 1, true},
		{"malformed migrated count", true, 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newBlockProtocolFixture(t, true)
				done := make(chan error, 1)
				go func() { _, err := fixture.lane.FetchBlock(t.Context(), fixture.demand, nil); done <- err }()
				synctest.Wait()
				call := onlyActiveCall(t, fixture.lane.rpc)
				carrier := fixture.lane.identity
				if test.migrated {
					carrier.ID++
					carrier.Epoch = 1
				}
				body, err := contentflow.EncodeOperationComplete(test.count)
				if err != nil {
					t.Fatal(err)
				}
				message, err := protocolsession.NewMessage(protocolsession.MessageOperationComplete, new(call.ID()), body)
				if err != nil {
					t.Fatal(err)
				}
				sendTestMessageOnLane(t, fixture.runtime, carrier, message)
				synctest.Wait()
				err = <-done
				retry := reflect.TypeOf(err) == reflect.TypeOf(transferlanes.NewDemandReassignableAfterRetirement(sessioncore.ErrLaneUnavailable))
				if retry != test.wantRetry {
					t.Fatalf("retry=%v want=%v: %v", retry, test.wantRetry, err)
				}
				if !test.wantRetry && !errors.Is(err, session.ErrOperationMissing) {
					t.Fatalf("protocol error changed: %v", err)
				}
				assertRequestsRetired(t, fixture.lane.rpc)
				cause := sessionobs.ProtocolOperationCauseProtocolFailure
				if test.wantRetry {
					cause = sessionobs.ProtocolOperationCauseLaneUnavailable
				}
				events := fixture.recorder.snapshot()
				if len(events) != 1 || events[0].Cause != cause {
					t.Fatalf("completion trace: %+v", events)
				}
			})
		})
	}
}
