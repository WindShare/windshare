package lanewriter

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestLaneWriterNewRejectsNilDependencies(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	if _, err := New(nil, &passThroughSealer{}); !errors.Is(err, protocolsession.ErrNilRuntimeDependency) {
		t.Fatalf("New(nil, sealer) err=%v, want ErrNilRuntimeDependency", err)
	}
	if _, err := New(base, nil); !errors.Is(err, protocolsession.ErrNilRuntimeDependency) {
		t.Fatalf("New(channel, nil) err=%v, want ErrNilRuntimeDependency", err)
	}
}

func TestLaneWriterPriorityBurstFairnessAndTerminalPreemption(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := New(base, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}

	// Queue > MaximumControlBurst control frames and 2 data frames before starting
	// the writer so scheduling order is deterministic.
	for i := range protocolsession.MaximumControlBurst + 2 {
		msg := newTestMessage(t, protocolsession.MessageListChildren, byte(i+1), []byte{0xa0})
		if err := writer.EnqueueControl(msg, nil); err != nil {
			t.Fatalf("enqueue control %d: %v", i, err)
		}
	}
	for i := range 2 {
		msg := newTestMessage(t, protocolsession.MessageBlockFragment, byte(50+i), []byte{0xa0})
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
	blocking := &blockingChannel{
		memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
	}
	sealer := &passThroughSealer{}
	writer, err := New(blocking, sealer)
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
			newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}),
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
			newTestMessage(t, protocolsession.MessageListChildren, 2, []byte{0xa0}),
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
	writer, err := New(base, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	var drained atomic.Int32
	onDrained := func(delivered bool) {
		if !delivered {
			drained.Add(1)
		}
	}
	urgentMsg := newTestMessage(t, protocolsession.MessageLaneAttach, 10, []byte{0xa0})
	if err := writer.EnqueueControl(urgentMsg, onDrained); err != nil {
		t.Fatal(err)
	}
	msg := newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0})
	if err := writer.EnqueueControl(msg, onDrained); err != nil {
		t.Fatal(err)
	}
	bgMsg := newTestMessage(t, protocolsession.MessagePeerCandidate, 11, []byte{0xa0})
	if err := writer.EnqueueControl(bgMsg, onDrained); err != nil {
		t.Fatal(err)
	}
	dataMsg := newTestMessage(t, protocolsession.MessageBlockFragment, 2, []byte{0xa0})
	if _, err := writer.enqueue(writeClassData, dataMsg, onDrained); err != nil {
		t.Fatal(err)
	}
	if writer.DeliveringTerminal() {
		t.Fatal("writer reported DeliveringTerminal before terminal enqueue")
	}
	termMsg := newTestMessage(t, protocolsession.MessageSessionTerminal, 0, []byte{0xa0})
	termSend, err := writer.EnqueueTerminal(termMsg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if drained.Load() != 4 {
		t.Fatalf("terminal drained %d callbacks, want 4", drained.Load())
	}
	writer.mu.Lock()
	remainingQueued := writer.queuedControlFramesLocked() + writer.queue.dataUsage.frames
	writer.mu.Unlock()
	if remainingQueued != 0 {
		t.Fatalf("post-terminal queued frames = %d, want 0", remainingQueued)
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
	if !res.Settled || res.Err != nil || res.Disposition != framechannel.SendAccepted {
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

func TestWriterDropsBorrowedBlockBeforeTransportWait(t *testing.T) {
	// A caller can cancel after sealing while the lane is still waiting for
	// capacity. Even a short last fragment would then keep its whole block live.
	header := []byte{protocolsession.FragmentCodecVersion, byte(protocolsession.MessageBlockFragment), 1, 0}
	header = protocolsession.OperationID(1).AppendBigEndian(header)
	source := protocolsession.BorrowFragmentSource(make([]byte, framechannel.MaxFrameSize))
	tail, err := source.BorrowedMessage(header, source.Len()-1, source.Len())
	if err != nil {
		t.Fatal(err)
	}
	entry, err := prepareWriteEntry(writeClassData, tail, nil)
	if err != nil {
		t.Fatal(err)
	}
	channel := &scriptedSendChannel{
		started: make(chan struct{}),
		onSend: func(context.Context) error {
			if entry.message.PlaintextLen() != 0 {
				t.Fatal("in-flight write still retains the plaintext during transport send")
			}
			return io.ErrClosedPipe
		},
	}
	writer, err := New(channel, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.deliver(t.Context(), entry); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("transport failure = %v", err)
	}
}

func TestLaneWriterDeliveryErrorWrapsSealAndSendFailures(t *testing.T) {
	t.Run("seal failure", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		sealErr := errors.New("seal failure")
		writer, err := New(base, failingSealer{err: sealErr})
		if err != nil {
			t.Fatal(err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(context.Background()) }()

		sendErr := writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		var deliveryErr *DeliveryError
		if !errors.As(sendErr, &deliveryErr) || !errors.Is(sendErr, sealErr) || !protocolsession.IsNotSent(sendErr) {
			t.Fatalf("seal sendErr=%v, want MarkNotSent(*DeliveryError wrapping sealErr)", sendErr)
		}
		if err := <-runDone; !errors.As(err, &deliveryErr) || !errors.Is(err, sealErr) {
			t.Fatalf("seal runErr=%v, want *DeliveryError wrapping sealErr", err)
		}
	})

	t.Run("transport send failure", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		ch := &scriptedSendChannel{
			memoryChannel: base,
			started:       make(chan struct{}),
			onSend:        func(context.Context) error { return io.ErrClosedPipe },
		}
		writer, err := New(ch, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(context.Background()) }()

		sendErr := writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		var deliveryErr *DeliveryError
		if !errors.As(sendErr, &deliveryErr) || !errors.Is(sendErr, io.ErrClosedPipe) || protocolsession.IsNotSent(sendErr) {
			t.Fatalf("send sendErr=%v, want unmarked *DeliveryError wrapping io.ErrClosedPipe", sendErr)
		}
		if err := <-runDone; !errors.As(err, &deliveryErr) || !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("send runErr=%v, want *DeliveryError wrapping io.ErrClosedPipe", err)
		}
	})
}

func TestLaneWriterStopDrainsAllControlTiersAndData(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()
	blocking := &blockingChannel{
		memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
	}
	writer, err := New(blocking, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stopRun := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- writer.Run(runCtx) }()

	if err := writer.EnqueueControl(newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil); err != nil {
		t.Fatal(err)
	}
	<-blocking.started

	var drained atomic.Int32
	onDrained := func(delivered bool) {
		if !delivered {
			drained.Add(1)
		}
	}
	specs := []struct {
		class writeClass
		kind  protocolsession.MessageKind
		op    byte
	}{
		{writeClassControl, protocolsession.MessageLaneAttach, 10},
		{writeClassControl, protocolsession.MessageRequestBlocks, 11},
		{writeClassControl, protocolsession.MessagePeerCandidate, 12},
		{writeClassData, protocolsession.MessageBlockFragment, 13},
	}
	entries := make([]*writeEntry, 0, len(specs))
	for _, spec := range specs {
		entry, err := writer.enqueue(spec.class, newTestMessage(t, spec.kind, spec.op, []byte{0xa0}), onDrained)
		if err != nil {
			t.Fatalf("enqueue kind %d: %v", spec.kind, err)
		}
		entries = append(entries, entry)
	}

	stopRun()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("writer Run err=%v, want context.Canceled", err)
	}
	if drained.Load() != int32(len(specs)) {
		t.Fatalf("stop drained %d callbacks, want %d", drained.Load(), len(specs))
	}
	for _, entry := range entries {
		<-entry.done
		if !errors.Is(entry.err, protocolsession.ErrWriterStopped) || !protocolsession.IsNotSent(entry.err) {
			t.Fatalf("kind %d stop err=%v, want MarkNotSent(ErrWriterStopped)", entry.message.Kind(), entry.err)
		}
	}
	writer.mu.Lock()
	remaining := writer.queuedControlFramesLocked() + writer.queue.dataUsage.frames
	bursts := writer.queue.controlBurst + writer.queue.urgentControlBurst + writer.queue.normalControlBurst
	writer.mu.Unlock()
	if remaining != 0 || bursts != 0 {
		t.Fatalf("post-stop remaining=%d bursts=%d, want 0/0", remaining, bursts)
	}
}

func TestLaneWriterStopOmitsBareLaneCancellationFromDrainedEntries(t *testing.T) {
	t.Run("bare lane cancel cleans both in-flight and drained entries", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		blocking := &blockingChannel{
			memoryChannel: base, started: make(chan struct{}), release: make(chan struct{}),
		}
		writer, err := New(blocking, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		laneCtx, cancelLane := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(laneCtx) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		}()
		<-blocking.started
		queuedErr := make(chan error, 1)
		go func() {
			queuedErr <- writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessagePeerOffer, 2, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			queued := writer.queuedControlFramesLocked()
			writer.mu.Unlock()
			if queued == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		cancelLane()
		close(blocking.release)
		if err := <-runDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("writer.Run err = %v, want context.Canceled", err)
		}
		gotFirst := <-firstErr
		if !errors.Is(gotFirst, protocolsession.ErrWriterStopped) || protocolsession.IsNotSent(gotFirst) ||
			errors.Is(gotFirst, context.Canceled) {
			t.Fatalf("in-flight send on lane cancel = %v (notSent=%v), want unmarked ErrWriterStopped without context.Canceled",
				gotFirst, protocolsession.IsNotSent(gotFirst))
		}
		gotQueued := <-queuedErr
		if !errors.Is(gotQueued, protocolsession.ErrWriterStopped) || !protocolsession.IsNotSent(gotQueued) ||
			errors.Is(gotQueued, context.Canceled) {
			t.Fatalf("drained queued send on lane cancel = %v (notSent=%v), want MarkNotSent(ErrWriterStopped) without context.Canceled",
				gotQueued, protocolsession.IsNotSent(gotQueued))
		}
	})

	t.Run("SendRetired wrapping transport cause stays preserved even during lane cancel", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		ch := &scriptedSendChannel{
			memoryChannel: base,
			started:       make(chan struct{}),
			onSend: func(ctx context.Context) error {
				<-ctx.Done()
				return framechannel.RetireSend(io.ErrClosedPipe)
			},
		}
		writer, err := New(ch, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		laneCtx, cancelLane := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(laneCtx) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessagePeerOffer, 1, []byte{0xa0}), nil)
		}()
		<-ch.started
		cancelLane()
		if err := <-runDone; !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("writer.Run err = %v, want io.ErrClosedPipe", err)
		}
		got := <-firstErr
		if !errors.Is(got, io.ErrClosedPipe) || !protocolsession.IsNotSent(got) {
			t.Fatalf("SendRetired transport cause = %v (notSent=%v), want MarkNotSent with io.ErrClosedPipe",
				got, protocolsession.IsNotSent(got))
		}
	})

	t.Run("real transport failure is preserved on in-flight and drained entries", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		release := make(chan struct{})
		ch := &scriptedSendChannel{
			memoryChannel: base,
			started:       make(chan struct{}),
			onSend: func(context.Context) error {
				<-release
				return io.ErrClosedPipe
			},
		}
		writer, err := New(ch, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- writer.Run(context.Background()) }()

		firstErr := make(chan error, 1)
		go func() {
			firstErr <- writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil)
		}()
		<-ch.started
		queuedErr := make(chan error, 1)
		go func() {
			queuedErr <- writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessagePeerOffer, 2, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			queued := writer.queuedControlFramesLocked()
			writer.mu.Unlock()
			if queued == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(release)
		<-runDone
		gotFirst := <-firstErr
		gotQueued := <-queuedErr
		if !errors.Is(gotFirst, io.ErrClosedPipe) {
			t.Fatalf("in-flight real transport failure = %v, want io.ErrClosedPipe", gotFirst)
		}
		if !errors.Is(gotQueued, io.ErrClosedPipe) || !protocolsession.IsNotSent(gotQueued) {
			t.Fatalf("drained real transport failure = %v, want MarkNotSent with io.ErrClosedPipe", gotQueued)
		}
	})
}

type recordingControlChannel struct {
	*memoryChannel
	controlSends atomic.Int32
	dataSends    atomic.Int32
}

func (c *recordingControlChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.dataSends.Add(1)
	return c.memoryChannel.Send(ctx, frame)
}

func (c *recordingControlChannel) SendControl(ctx context.Context, frame framechannel.Frame) error {
	c.controlSends.Add(1)
	return c.memoryChannel.Send(ctx, frame)
}

type ownershipUnwrapChannel struct {
	protocolsession.FrameChannel
}

func (w *ownershipUnwrapChannel) Unwrap() framechannel.Channel { return w.FrameChannel }

type sendInterceptingChannel struct {
	protocolsession.FrameChannel
	intercepted atomic.Int32
}

func (w *sendInterceptingChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	w.intercepted.Add(1)
	return w.FrameChannel.Send(ctx, frame)
}

func TestWriterResolvesControlSenderThroughOwnershipWrappers(t *testing.T) {
	t.Run("unwrapping wrappers preserve SendControl while data stays on Send", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		controlBase := &recordingControlChannel{memoryChannel: base}
		wrapped := &ownershipUnwrapChannel{FrameChannel: &ownershipUnwrapChannel{FrameChannel: controlBase}}

		writer, err := New(wrapped, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- writer.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		if err := writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil); err != nil {
			t.Fatalf("SendControl: %v", err)
		}
		if err := writer.SendData(context.Background(), newTestMessage(t, protocolsession.MessageBlockFragment, 2, []byte("payload")), nil); err != nil {
			t.Fatalf("SendData: %v", err)
		}
		if controlBase.controlSends.Load() != 1 || controlBase.dataSends.Load() != 1 {
			t.Fatalf("control=%d data=%d, want 1 and 1", controlBase.controlSends.Load(), controlBase.dataSends.Load())
		}
	})

	t.Run("non-unwrapping Send interceptor is never bypassed", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		t.Cleanup(func() {
			_ = base.Close()
			_ = peer.Close()
		})
		controlBase := &recordingControlChannel{memoryChannel: base}
		interceptor := &sendInterceptingChannel{FrameChannel: controlBase}
		wrapped := &ownershipUnwrapChannel{FrameChannel: interceptor}

		writer, err := New(wrapped, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- writer.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		if err := writer.SendControl(context.Background(), newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil); err != nil {
			t.Fatalf("SendControl: %v", err)
		}
		if interceptor.intercepted.Load() != 1 || controlBase.controlSends.Load() != 0 {
			t.Fatalf("intercepted=%d controlSends=%d, want 1 and 0", interceptor.intercepted.Load(), controlBase.controlSends.Load())
		}
	})
}
