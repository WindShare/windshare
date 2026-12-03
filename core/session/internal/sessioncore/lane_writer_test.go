package sessioncore

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type testPassThroughSealer struct {
	seq atomic.Uint64
}

func (s *testPassThroughSealer) Seal(plaintext []byte) (protocolsession.SealedEnvelope, error) {
	n := s.seq.Add(1)
	return protocolsession.SealedEnvelope{Sequence: n, Frame: append([]byte(nil), plaintext...)}, nil
}

func newTestLaneWriterMessage(t *testing.T, kind protocolsession.MessageKind, opByte byte, body []byte) protocolsession.Message {
	t.Helper()
	if kind == protocolsession.MessageBlockFragment {
		fragments, err := contentflow.FragmentRecord(protocolsession.OperationID(opByte), body)
		if err != nil {
			t.Fatal(err)
		}
		return fragments[0]
	}
	var idPtr *protocolsession.OperationID
	if kind != protocolsession.MessageSessionTerminal && !kind.IsSessionControl() {
		id := protocolsession.OperationID(opByte)
		idPtr = &id
	}
	msg, err := protocolsession.NewMessage(kind, idPtr, body)
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestLaneWriterPriorityBurstFairnessAndTerminalPreemption(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := newLaneWriter(base, &testPassThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}

	// Queue > MaximumControlBurst control frames and 2 data frames before starting
	// the writer so scheduling order is deterministic.
	for i := range protocolsession.MaximumControlBurst + 2 {
		msg := newTestLaneWriterMessage(t, protocolsession.MessageListChildren, byte(i+1), []byte{0xa0})
		if err := writer.EnqueueControl(msg, nil); err != nil {
			t.Fatalf("enqueue control %d: %v", i, err)
		}
	}
	for i := range 2 {
		msg := newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, byte(50+i), []byte{0xa0})
		if _, err := writer.enqueue(writeClassData, msg, nil); err != nil {
			t.Fatalf("enqueue data %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- writer.Run(ctx) }()

	received := make([]protocolsession.MessageKind, 0, protocolsession.MaximumControlBurst+4)
	for range protocolsession.MaximumControlBurst + 4 {
		select {
		case frame := <-peer.Recv():
			msg, decErr := protocolsession.DecodeMessage(frame)
			if decErr != nil {
				t.Fatal(decErr)
			}
			received = append(received, msg.Kind())
		case <-time.After(time.Second):
			t.Fatal("timed out draining scheduled frames")
		}
	}
	// First MaximumControlBurst must be control, followed immediately by a data frame
	// for burst fairness.
	for i := range protocolsession.MaximumControlBurst {
		if received[i] != protocolsession.MessageListChildren {
			t.Fatalf("slot %d = kind %d, want control", i, received[i])
		}
	}
	if received[protocolsession.MaximumControlBurst] != protocolsession.MessageBlockFragment {
		t.Fatalf("burst yield slot = kind %d, want data", received[protocolsession.MaximumControlBurst])
	}
	cancel()
	<-done
}

func TestLaneWriterCancelQueuedVsInFlightPreservesAEADMonotonicity(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()
	blocking := &blockingRuntimeLaneChannel{
		memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
	}
	sealer := &testPassThroughSealer{}
	writer, err := newLaneWriter(blocking, sealer)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- writer.Run(ctx) }()

	// First send enters transport and blocks.
	var firstDone atomic.Int32
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstErrCh := make(chan error, 1)
	go func() {
		firstErrCh <- writer.SendControl(
			firstCtx,
			newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}),
			func(deliveredOrUncertain bool) {
				if deliveredOrUncertain {
					firstDone.Store(1)
				} else {
					firstDone.Store(-1)
				}
			},
		)
	}()
	<-blocking.started

	// Second send sits queued behind the in-flight send; canceling it must withdraw
	// it before sealing (NotSent == true, onDone(false)).
	var secondDone atomic.Int32
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	secondErrCh := make(chan error, 1)
	go func() {
		secondErrCh <- writer.SendControl(
			secondCtx,
			newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 2, []byte{0xa0}),
			func(deliveredOrUncertain bool) {
				if deliveredOrUncertain {
					secondDone.Store(1)
				} else {
					secondDone.Store(-1)
				}
			},
		)
	}()
	// Wait until second entry is queued.
	for {
		writer.mu.Lock()
		queued := writer.queuedControlFramesLocked()
		writer.mu.Unlock()
		if queued == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancelSecond()
	secondErr := <-secondErrCh
	if !errors.Is(secondErr, context.Canceled) || !protocolsession.IsNotSent(secondErr) {
		t.Fatalf("queued cancel err=%v notSent=%v", secondErr, protocolsession.IsNotSent(secondErr))
	}
	if secondDone.Load() != -1 {
		t.Fatalf("queued cancel onDone=%d, want -1 (false)", secondDone.Load())
	}

	// Cancel the in-flight send: caller wakes with unmarked context.Canceled
	// (NotSent == false), while physical send still completes on lane lifetime.
	cancelFirst()
	firstErr := <-firstErrCh
	if !errors.Is(firstErr, context.Canceled) || protocolsession.IsNotSent(firstErr) {
		t.Fatalf("in-flight cancel err=%v notSent=%v", firstErr, protocolsession.IsNotSent(firstErr))
	}
	close(blocking.release)
	select {
	case <-peer.Recv():
	case <-time.After(time.Second):
		t.Fatal("in-flight sealed frame never finished on lane lifetime")
	}
	if sealer.seq.Load() != 1 {
		t.Fatalf("sealer sequences=%d, want 1 (withdrawn frame must not seal)", sealer.seq.Load())
	}
	cancel()
	<-runDone
	if firstDone.Load() != 1 {
		t.Fatalf("in-flight completion onDone=%d, want 1 (true)", firstDone.Load())
	}
}

func TestLaneWriterTerminalPreemptsQueuedAndRejectsSubsequentSends(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()
	writer, err := newLaneWriter(base, &testPassThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	var drained atomic.Int32
	msg := newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0})
	if err := writer.EnqueueControl(msg, func(delivered bool) {
		if !delivered {
			drained.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	dataMsg := newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, 2, []byte{0xa0})
	if _, err := writer.enqueue(writeClassData, dataMsg, func(delivered bool) {
		if !delivered {
			drained.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if writer.DeliveringTerminal() {
		t.Fatal("writer reported DeliveringTerminal before terminal enqueue")
	}
	termMsg := newTestLaneWriterMessage(t, protocolsession.MessageSessionTerminal, 0, []byte{0xa0})
	termSend, err := writer.EnqueueTerminal(termMsg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if drained.Load() != 2 {
		t.Fatalf("terminal drained %d callbacks, want 2", drained.Load())
	}
	if writer.Accepting() || !writer.Active() || !writer.DeliveringTerminal() {
		t.Fatalf(
			"post-enqueue writer states accepting=%t active=%t terminal=%t, want false/true/true",
			writer.Accepting(), writer.Active(), writer.DeliveringTerminal(),
		)
	}
	if err := writer.SendControl(context.Background(), msg, nil); !errors.Is(err, protocolsession.ErrWriterTerminal) || !protocolsession.IsNotSent(err) {
		t.Fatalf("post-terminal control err=%v", err)
	}
	if err := writer.SendData(context.Background(), msg, nil); !errors.Is(err, protocolsession.ErrMessageClass) {
		t.Fatalf("wrong class err=%v", err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- writer.Run(context.Background()) }()
	res := termSend.Await(context.Background())
	if !res.settled || res.err != nil || res.disposition != framechannel.SendAccepted {
		t.Fatalf("terminal await=%+v", res)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("writer run after terminal=%v", err)
	}
	if writer.Accepting() || writer.Active() || writer.DeliveringTerminal() {
		t.Fatalf(
			"stopped writer states accepting=%t active=%t terminal=%t, want false/false/false",
			writer.Accepting(), writer.Active(), writer.DeliveringTerminal(),
		)
	}
	// Only the terminal frame must have crossed the wire.
	select {
	case frame := <-peer.Recv():
		decoded, decErr := protocolsession.DecodeMessage(frame)
		if decErr != nil || decoded.Kind() != protocolsession.MessageSessionTerminal {
			t.Fatalf("received frame=%+v err=%v", decoded, decErr)
		}
	case <-time.After(time.Second):
		t.Fatal("terminal frame missing")
	}
	select {
	case extra := <-peer.Recv():
		t.Fatalf("preempted frame leaked onto wire: %x", extra)
	default:
	}
	// Verify concurrent Run rejection.
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := writer.Run(context.Background()); !errors.Is(err, protocolsession.ErrWriterStopped) {
			t.Errorf("second Run err=%v", err)
		}
	})
	wg.Wait()
}

func TestLaneWriterControlPriorityTiersAndHandshakeOrdering(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := newLaneWriter(base, &testPassThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue background ICE candidates first, then normal catalog/handshake
	// frames, then urgent lane_attach / peer_path_control.
	for i := range 3 {
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, byte(10+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue candidate %d: %v", i, err)
		}
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessageCatalogResult, 20, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue catalog result: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessagePeerAnswer, 21, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue peer answer: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, 22, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue lane attach: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue peer path control: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- writer.Run(ctx) }()

	want := []protocolsession.MessageKind{
		protocolsession.MessageLaneAttach,
		protocolsession.MessagePeerPathControl,
		protocolsession.MessageCatalogResult,
		protocolsession.MessagePeerAnswer,
		protocolsession.MessagePeerCandidate,
		protocolsession.MessagePeerCandidate,
		protocolsession.MessagePeerCandidate,
	}
	for i, wantKind := range want {
		select {
		case frame := <-peer.Recv():
			msg, decErr := protocolsession.DecodeMessage(frame)
			if decErr != nil {
				t.Fatal(decErr)
			}
			if msg.Kind() != wantKind {
				t.Fatalf("slot %d = kind %d, want %d", i, msg.Kind(), wantKind)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for frame %d", i)
		}
	}
	cancel()
	<-done
}

func TestLaneWriterNormalControlYieldsToBackgroundWithoutOvertakingPeerHandshake(t *testing.T) {
	t.Run("yields after burst of normal requests", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.MaximumControlBurst + 2 {
			if err := writer.EnqueueControl(
				newTestLaneWriterMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, 99, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- writer.Run(ctx) }()

		var got []protocolsession.MessageKind
		for range protocolsession.MaximumControlBurst + 3 {
			frame := <-peer.Recv()
			msg, decErr := protocolsession.DecodeMessage(frame)
			if decErr != nil {
				t.Fatal(decErr)
			}
			got = append(got, msg.Kind())
		}
		if got[protocolsession.MaximumControlBurst] != protocolsession.MessagePeerCandidate {
			t.Fatalf("slot %d = kind %d, want MessagePeerCandidate after normal burst", protocolsession.MaximumControlBurst, got[protocolsession.MaximumControlBurst])
		}
		cancel()
		<-done
	})

	t.Run("does not let candidate overtake queued peer offer", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.MaximumControlBurst {
			if err := writer.EnqueueControl(
				newTestLaneWriterMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerOffer, 50, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, 50, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- writer.Run(ctx) }()

		offerIdx, candidateIdx := -1, -1
		for i := range protocolsession.MaximumControlBurst + 2 {
			frame := <-peer.Recv()
			msg, decErr := protocolsession.DecodeMessage(frame)
			if decErr != nil {
				t.Fatal(decErr)
			}
			if msg.Kind() == protocolsession.MessagePeerOffer {
				offerIdx = i
			}
			if msg.Kind() == protocolsession.MessagePeerCandidate {
				candidateIdx = i
			}
		}
		if offerIdx < 0 || candidateIdx < 0 || offerIdx >= candidateIdx {
			t.Fatalf("peer_offer idx=%d, peer_candidate idx=%d: candidate overtook offer", offerIdx, candidateIdx)
		}
		cancel()
		<-done
	})
}

func TestLaneWriterControlsPreemptOngoingDataStreamWithoutBurstLockIn(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := newLaneWriter(base, &testPassThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if _, err := writer.enqueue(
			writeClassData,
			newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, byte(1+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue data %d: %v", i, err)
		}
	}

	// Simulate an active data stream that has already emitted its first fragment.
	first := writer.popNext()
	if first == nil || first.kind != protocolsession.MessageBlockFragment {
		t.Fatalf("first pop = %v, want MessageBlockFragment", first)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessagePeerAnswer, 20, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, 21, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}

	want := []protocolsession.MessageKind{
		protocolsession.MessageLaneAttach,
		protocolsession.MessagePeerAnswer,
		protocolsession.MessageBlockFragment,
	}
	for i, wantKind := range want {
		entry := writer.popNext()
		if entry == nil || entry.kind != wantKind {
			t.Fatalf("slot %d = %v, want kind %d", i, entry, wantKind)
		}
	}
}

func TestLaneWriterBackgroundBurstDoesNotBlockUrgentBehindData(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := newLaneWriter(base, &testPassThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range protocolsession.MaximumControlBurst {
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, byte(1+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue candidate %d: %v", i, err)
		}
	}
	for i := range 4 {
		if _, err := writer.enqueue(
			writeClassData,
			newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, byte(50+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue data %d: %v", i, err)
		}
	}

	// Drain a full burst of background candidates while data waits.
	for i := range protocolsession.MaximumControlBurst {
		entry := writer.popNext()
		if entry == nil || entry.kind != protocolsession.MessagePeerCandidate {
			t.Fatalf("background slot %d = %v, want MessagePeerCandidate", i, entry)
		}
	}

	// An urgent control arriving after the background burst must still run ahead
	// of data, while trailing background candidates yield one data frame first.
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, 90, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.EnqueueControl(
		newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, 91, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}

	want := []protocolsession.MessageKind{
		protocolsession.MessageLaneAttach,
		protocolsession.MessageBlockFragment,
		protocolsession.MessagePeerCandidate,
		protocolsession.MessageBlockFragment,
	}
	for i, wantKind := range want {
		entry := writer.popNext()
		if entry == nil || entry.kind != wantKind {
			t.Fatalf("post-burst slot %d = %v, want kind %d", i, entry, wantKind)
		}
	}
}

func TestLaneWriterUrgentFloodYieldsSingleDataFrameAndIgnoresIdleHistory(t *testing.T) {
	t.Run("bounds sustained urgent flood against waiting data", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for range protocolsession.MaximumControlBurst + 2 {
			if err := writer.EnqueueControl(
				newTestLaneWriterMessage(t, protocolsession.MessageTURNControl, 0, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			if _, err := writer.enqueue(
				writeClassData,
				newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}

		for i := range protocolsession.MaximumControlBurst {
			entry := writer.popNext()
			if entry == nil || entry.kind != protocolsession.MessageTURNControl {
				t.Fatalf("slot %d = %v, want MessageTURNControl", i, entry)
			}
		}
		wantTail := []protocolsession.MessageKind{
			protocolsession.MessageBlockFragment,
			protocolsession.MessageTURNControl,
			protocolsession.MessageTURNControl,
			protocolsession.MessageBlockFragment,
		}
		for i, wantKind := range wantTail {
			entry := writer.popNext()
			if entry == nil || entry.kind != wantKind {
				t.Fatalf("tail slot %d = %v, want kind %d", i, entry, wantKind)
			}
		}
	})

	t.Run("idle urgent controls do not accumulate burst debt against later data", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for range protocolsession.MaximumControlBurst {
			if err := writer.EnqueueControl(
				newTestLaneWriterMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
			entry := writer.popNext()
			if entry == nil || entry.kind != protocolsession.MessagePeerPathControl {
				t.Fatalf("idle drain = %v, want MessagePeerPathControl", entry)
			}
		}
		if _, err := writer.enqueue(
			writeClassData,
			newTestLaneWriterMessage(t, protocolsession.MessageBlockFragment, 1, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		if err := writer.EnqueueControl(
			newTestLaneWriterMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		first := writer.popNext()
		if first == nil || first.kind != protocolsession.MessagePeerPathControl {
			t.Fatalf("first pop = %v, want MessagePeerPathControl", first)
		}
		second := writer.popNext()
		if second == nil || second.kind != protocolsession.MessageBlockFragment {
			t.Fatalf("second pop = %v, want MessageBlockFragment", second)
		}
	})
}

func TestLaneWriterAdmissionIsolationAcrossControlTiers(t *testing.T) {
	t.Run("normal frame saturation preserves urgent reserve", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.ControlQueueFrameLimit {
			msg := newTestLaneWriterMessage(t, protocolsession.MessageListChildren, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue normal %d: %v", i, err)
			}
		}
		overflowNormal := newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 201, []byte{0xa0})
		if err := writer.EnqueueControl(overflowNormal, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow normal err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		overflowBackground := newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, 202, []byte{0xa0})
		if err := writer.EnqueueControl(overflowBackground, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow background err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		for i := range protocolsession.UrgentControlQueueFrameLimit {
			msg := newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue urgent %d under normal saturation: %v", i, err)
			}
		}
		overflowUrgent := newTestLaneWriterMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0})
		if err := writer.EnqueueControl(overflowUrgent, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow urgent err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		popped := writer.popNext()
		if popped == nil || popped.kind != protocolsession.MessageLaneAttach {
			t.Fatalf("first pop = %v, want MessageLaneAttach", popped)
		}
		if err := writer.EnqueueControl(overflowUrgent, nil); err != nil {
			t.Fatalf("urgent enqueue after draining one urgent slot: %v", err)
		}
	})

	t.Run("normal byte saturation preserves urgent byte reserve", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := protocolsession.EncodeBody(make([]byte, 60*1024))
		if err != nil {
			t.Fatal(err)
		}
		largeNormal := newTestLaneWriterMessage(t, protocolsession.MessageCatalogResult, 1, payload)
		admitted := 0
		for {
			err := writer.EnqueueControl(largeNormal, nil)
			if err == nil {
				admitted++
				continue
			}
			if !errors.Is(err, protocolsession.ErrControlQueueFull) {
				t.Fatalf("fill normal byte budget err=%v, want ErrControlQueueFull", err)
			}
			break
		}
		if admitted == 0 || admitted >= protocolsession.ControlQueueFrameLimit {
			t.Fatalf("admitted=%d large normal frames, expected byte-bound saturation below %d frames",
				admitted, protocolsession.ControlQueueFrameLimit)
		}
		urgent := newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, 2, []byte{0xa0})
		if err := writer.EnqueueControl(urgent, nil); err != nil {
			t.Fatalf("urgent control rejected under normal byte saturation: %v", err)
		}
	})

	t.Run("background sub-cap prevents candidates from starving normal or urgent", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := newLaneWriter(base, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.BackgroundControlQueueFrameLimit {
			msg := newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue background %d: %v", i, err)
			}
		}
		extraCandidate := newTestLaneWriterMessage(t, protocolsession.MessagePeerCandidate, 201, []byte{0xa0})
		if err := writer.EnqueueControl(extraCandidate, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("background overflow err=%v, want ErrControlQueueFull", err)
		}
		remainingNormal := protocolsession.ControlQueueFrameLimit - protocolsession.BackgroundControlQueueFrameLimit
		for i := range remainingNormal {
			msg := newTestLaneWriterMessage(t, protocolsession.MessageRequestBlocks, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue normal %d after background cap: %v", i, err)
			}
		}
		extraNormal := newTestLaneWriterMessage(t, protocolsession.MessageRequestBlocks, 202, []byte{0xa0})
		if err := writer.EnqueueControl(extraNormal, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("normal overflow err=%v, want ErrControlQueueFull", err)
		}
		urgent := newTestLaneWriterMessage(t, protocolsession.MessageTURNControl, 0, []byte{0xa0})
		if err := writer.EnqueueControl(urgent, nil); err != nil {
			t.Fatalf("urgent control rejected after background+normal saturation: %v", err)
		}
	})

	t.Run("withdrawing a queued urgent frame restores urgent capacity", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()
		blocking := &blockingRuntimeLaneChannel{
			memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
		}
		writer, err := newLaneWriter(blocking, &testPassThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, stopRun := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(runCtx) }()
		defer func() {
			stopRun()
			close(blocking.release)
			<-runDone
		}()

		// Park the writer on one in-flight frame.
		if err := writer.EnqueueControl(newTestLaneWriterMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil); err != nil {
			t.Fatal(err)
		}
		<-blocking.started

		// Fill Urgent to cap - 1, then queue one cancelable Urgent SendControl.
		for i := range protocolsession.UrgentControlQueueFrameLimit - 1 {
			if err := writer.EnqueueControl(newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, byte(i+1), []byte{0xa0}), nil); err != nil {
				t.Fatalf("enqueue urgent %d: %v", i, err)
			}
		}
		urgentCtx, cancelUrgent := context.WithCancel(context.Background())
		urgentErrCh := make(chan error, 1)
		go func() {
			urgentErrCh <- writer.SendControl(urgentCtx, newTestLaneWriterMessage(t, protocolsession.MessageLaneAttach, 99, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			urgentQueued := writer.controlUsage[controlPriorityUrgent].frames
			writer.mu.Unlock()
			if urgentQueued == protocolsession.UrgentControlQueueFrameLimit {
				break
			}
			time.Sleep(time.Millisecond)
		}
		probe := newTestLaneWriterMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0})
		if err := writer.EnqueueControl(probe, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("urgent probe while full err=%v, want ErrControlQueueFull", err)
		}
		cancelUrgent()
		if err := <-urgentErrCh; !errors.Is(err, context.Canceled) || !protocolsession.IsNotSent(err) {
			t.Fatalf("canceled queued urgent err=%v, want MarkNotSent(context.Canceled)", err)
		}
		if err := writer.EnqueueControl(probe, nil); err != nil {
			t.Fatalf("urgent enqueue after withdrawal failed: %v", err)
		}
	})
}
