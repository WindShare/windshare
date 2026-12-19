package lanewriter

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestLaneWriterControlPriorityTiersAndHandshakeOrdering(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := New(base, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue background ICE candidates first, then normal catalog/handshake
	// frames, then urgent lane_attach / peer_path_control.
	for i := range 3 {
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerCandidate, byte(10+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue candidate %d: %v", i, err)
		}
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessageCatalogResult, 20, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue catalog result: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessagePeerAnswer, 21, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue peer answer: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessageLaneAttach, 22, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatalf("enqueue lane attach: %v", err)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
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

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.MaximumControlBurst + 2 {
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerCandidate, 99, []byte{0xa0}),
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

	for _, tc := range []struct {
		name string
		kind protocolsession.MessageKind
	}{
		{name: "peer_offer", kind: protocolsession.MessagePeerOffer},
		{name: "peer_answer", kind: protocolsession.MessagePeerAnswer},
	} {
		t.Run("does not let candidate overtake queued "+tc.name+" then yields before trailing normal", func(t *testing.T) {
			base, peer := newMemoryChannelPair()
			defer base.Close()
			defer peer.Close()

			writer, err := New(base, &passThroughSealer{})
			if err != nil {
				t.Fatal(err)
			}
			for i := range protocolsession.MaximumControlBurst {
				if err := writer.EnqueueControl(
					newTestMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
					nil,
				); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.EnqueueControl(
				newTestMessage(t, tc.kind, 50, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessagePeerCandidate, 50, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessageRequestBlocks, 99, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- writer.Run(ctx) }()

			handshakeIdx, candidateIdx, trailingIdx := -1, -1, -1
			for i := range protocolsession.MaximumControlBurst + 3 {
				frame := <-peer.Recv()
				msg, decErr := protocolsession.DecodeMessage(frame)
				if decErr != nil {
					t.Fatal(decErr)
				}
				switch msg.Kind() {
				case tc.kind:
					handshakeIdx = i
				case protocolsession.MessagePeerCandidate:
					candidateIdx = i
				case protocolsession.MessageRequestBlocks:
					if opID, ok := msg.OperationID(); ok && opID == protocolsession.OperationID(99) {
						trailingIdx = i
					}
				}
			}
			if handshakeIdx < 0 || candidateIdx < 0 || trailingIdx < 0 {
				t.Fatalf("missing indices handshake=%d candidate=%d trailing=%d", handshakeIdx, candidateIdx, trailingIdx)
			}
			if handshakeIdx >= candidateIdx {
				t.Fatalf("%s idx=%d, peer_candidate idx=%d: candidate overtook handshake", tc.name, handshakeIdx, candidateIdx)
			}
			if candidateIdx >= trailingIdx {
				t.Fatalf("peer_candidate idx=%d, trailing request_blocks idx=%d: candidate did not yield ahead of trailing normal after %s drained", candidateIdx, trailingIdx, tc.name)
			}
			cancel()
			<-done
		})
	}

	t.Run("idle normal controls do not accumulate burst debt against later candidates", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		// Keep Normal non-empty across a full burst while Background is empty.
		for i := range protocolsession.MaximumControlBurst + 1 {
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		for i := range protocolsession.MaximumControlBurst {
			entry := writer.popNext()
			if entry == nil || entry.message.Kind() != protocolsession.MessageRequestBlocks {
				t.Fatalf("idle normal slot %d = %v, want MessageRequestBlocks", i, entry)
			}
		}
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerCandidate, 50, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		first := writer.popNext()
		if first == nil || first.message.Kind() != protocolsession.MessageRequestBlocks {
			t.Fatalf("first pop = %v, want MessageRequestBlocks ahead of freshly arrived candidate", first)
		}
		second := writer.popNext()
		if second == nil || second.message.Kind() != protocolsession.MessagePeerCandidate {
			t.Fatalf("second pop = %v, want MessagePeerCandidate", second)
		}
	})

	t.Run("withdrawing waiting candidates clears normal burst debt", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.MaximumControlBurst + 1 {
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessageRequestBlocks, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		candEntry, err := writer.enqueue(
			writeClassControl,
			newTestMessage(t, protocolsession.MessagePeerCandidate, 50, []byte{0xa0}),
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.MaximumControlBurst {
			entry := writer.popNext()
			if entry == nil || entry.message.Kind() != protocolsession.MessageRequestBlocks {
				t.Fatalf("burst slot %d = %v, want MessageRequestBlocks", i, entry)
			}
		}
		if err := writer.cancelQueuedOrLeaveInFlight(candEntry, context.Canceled); !errors.Is(err, context.Canceled) || !protocolsession.IsNotSent(err) {
			t.Fatalf("withdraw candidate err=%v, want MarkNotSent(context.Canceled)", err)
		}
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerCandidate, 51, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		first := writer.popNext()
		if first == nil || first.message.Kind() != protocolsession.MessageRequestBlocks {
			t.Fatalf("first pop after candidate withdrawal = %v, want MessageRequestBlocks", first)
		}
		second := writer.popNext()
		if second == nil || second.message.Kind() != protocolsession.MessagePeerCandidate {
			t.Fatalf("second pop after candidate withdrawal = %v, want MessagePeerCandidate", second)
		}
	})
}

func TestLaneWriterControlsPreemptOngoingDataStreamWithoutBurstLockIn(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := New(base, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if _, err := writer.enqueue(
			writeClassData,
			newTestMessage(t, protocolsession.MessageBlockFragment, byte(1+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue data %d: %v", i, err)
		}
	}

	// Simulate an active data stream that has already emitted its first fragment.
	first := writer.popNext()
	if first == nil || first.message.Kind() != protocolsession.MessageBlockFragment {
		t.Fatalf("first pop = %v, want MessageBlockFragment", first)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessagePeerAnswer, 20, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessageLaneAttach, 21, []byte{0xa0}),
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
		if entry == nil || entry.message.Kind() != wantKind {
			t.Fatalf("slot %d = %v, want kind %d", i, entry, wantKind)
		}
	}
}

func TestLaneWriterBackgroundBurstDoesNotBlockUrgentBehindData(t *testing.T) {
	base, peer := newMemoryChannelPair()
	defer base.Close()
	defer peer.Close()

	writer, err := New(base, &passThroughSealer{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range protocolsession.MaximumControlBurst {
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerCandidate, byte(1+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue candidate %d: %v", i, err)
		}
	}
	for i := range 4 {
		if _, err := writer.enqueue(
			writeClassData,
			newTestMessage(t, protocolsession.MessageBlockFragment, byte(50+i), []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatalf("enqueue data %d: %v", i, err)
		}
	}

	// Drain a full burst of background candidates while data waits.
	for i := range protocolsession.MaximumControlBurst {
		entry := writer.popNext()
		if entry == nil || entry.message.Kind() != protocolsession.MessagePeerCandidate {
			t.Fatalf("background slot %d = %v, want MessagePeerCandidate", i, entry)
		}
	}

	// An urgent control arriving after the background burst must still run ahead
	// of data, while trailing background candidates yield one data frame first.
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessagePeerCandidate, 90, []byte{0xa0}),
		nil,
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.EnqueueControl(
		newTestMessage(t, protocolsession.MessageLaneAttach, 91, []byte{0xa0}),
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
		if entry == nil || entry.message.Kind() != wantKind {
			t.Fatalf("post-burst slot %d = %v, want kind %d", i, entry, wantKind)
		}
	}
}

func TestLaneWriterUrgentFloodYieldsSingleDataFrameAndIgnoresIdleHistory(t *testing.T) {
	t.Run("bounds sustained urgent flood against waiting data", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for range protocolsession.MaximumControlBurst + 2 {
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessageTURNControl, 0, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 2 {
			if _, err := writer.enqueue(
				writeClassData,
				newTestMessage(t, protocolsession.MessageBlockFragment, byte(1+i), []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
		}

		for i := range protocolsession.MaximumControlBurst {
			entry := writer.popNext()
			if entry == nil || entry.message.Kind() != protocolsession.MessageTURNControl {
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
			if entry == nil || entry.message.Kind() != wantKind {
				t.Fatalf("tail slot %d = %v, want kind %d", i, entry, wantKind)
			}
		}
	})

	t.Run("idle urgent controls do not accumulate burst debt against later data", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for range protocolsession.MaximumControlBurst {
			if err := writer.EnqueueControl(
				newTestMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
				nil,
			); err != nil {
				t.Fatal(err)
			}
			entry := writer.popNext()
			if entry == nil || entry.message.Kind() != protocolsession.MessagePeerPathControl {
				t.Fatalf("idle drain = %v, want MessagePeerPathControl", entry)
			}
		}
		if _, err := writer.enqueue(
			writeClassData,
			newTestMessage(t, protocolsession.MessageBlockFragment, 1, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		if err := writer.EnqueueControl(
			newTestMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0}),
			nil,
		); err != nil {
			t.Fatal(err)
		}
		first := writer.popNext()
		if first == nil || first.message.Kind() != protocolsession.MessagePeerPathControl {
			t.Fatalf("first pop = %v, want MessagePeerPathControl", first)
		}
		second := writer.popNext()
		if second == nil || second.message.Kind() != protocolsession.MessageBlockFragment {
			t.Fatalf("second pop = %v, want MessageBlockFragment", second)
		}
	})
}

func TestLaneWriterAdmissionIsolationAcrossControlTiers(t *testing.T) {
	t.Run("normal frame saturation preserves urgent reserve", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.RegularControlQueueFrameLimit {
			msg := newTestMessage(t, protocolsession.MessageListChildren, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue normal %d: %v", i, err)
			}
		}
		overflowNormal := newTestMessage(t, protocolsession.MessageListChildren, 201, []byte{0xa0})
		if err := writer.EnqueueControl(overflowNormal, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow normal err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		overflowBackground := newTestMessage(t, protocolsession.MessagePeerCandidate, 202, []byte{0xa0})
		if err := writer.EnqueueControl(overflowBackground, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow background err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		for i := range protocolsession.UrgentControlQueueFrameLimit {
			msg := newTestMessage(t, protocolsession.MessageLaneAttach, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue urgent %d under normal saturation: %v", i, err)
			}
		}
		overflowUrgent := newTestMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0})
		if err := writer.EnqueueControl(overflowUrgent, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) || !protocolsession.IsNotSent(err) {
			t.Fatalf("overflow urgent err=%v, want MarkNotSent(ErrControlQueueFull)", err)
		}
		popped := writer.popNext()
		if popped == nil || popped.message.Kind() != protocolsession.MessageLaneAttach {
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

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := protocolsession.EncodeBody(make([]byte, 60*1024))
		if err != nil {
			t.Fatal(err)
		}
		largeNormal := newTestMessage(t, protocolsession.MessageCatalogResult, 1, payload)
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
		if admitted == 0 || admitted >= protocolsession.RegularControlQueueFrameLimit {
			t.Fatalf("admitted=%d large normal frames, expected byte-bound saturation below %d frames",
				admitted, protocolsession.RegularControlQueueFrameLimit)
		}
		urgent := newTestMessage(t, protocolsession.MessageLaneAttach, 2, []byte{0xa0})
		if err := writer.EnqueueControl(urgent, nil); err != nil {
			t.Fatalf("urgent control rejected under normal byte saturation: %v", err)
		}
	})

	t.Run("background sub-cap prevents candidates from starving normal or urgent", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range protocolsession.BackgroundControlQueueFrameLimit {
			msg := newTestMessage(t, protocolsession.MessagePeerCandidate, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue background %d: %v", i, err)
			}
		}
		extraCandidate := newTestMessage(t, protocolsession.MessagePeerCandidate, 201, []byte{0xa0})
		if err := writer.EnqueueControl(extraCandidate, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("background overflow err=%v, want ErrControlQueueFull", err)
		}
		remainingNormal := protocolsession.RegularControlQueueFrameLimit - protocolsession.BackgroundControlQueueFrameLimit
		for i := range remainingNormal {
			msg := newTestMessage(t, protocolsession.MessageRequestBlocks, byte(i%200+1), []byte{0xa0})
			if err := writer.EnqueueControl(msg, nil); err != nil {
				t.Fatalf("enqueue normal %d after background cap: %v", i, err)
			}
		}
		extraNormal := newTestMessage(t, protocolsession.MessageRequestBlocks, 202, []byte{0xa0})
		if err := writer.EnqueueControl(extraNormal, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("normal overflow err=%v, want ErrControlQueueFull", err)
		}
		urgent := newTestMessage(t, protocolsession.MessageTURNControl, 0, []byte{0xa0})
		if err := writer.EnqueueControl(urgent, nil); err != nil {
			t.Fatalf("urgent control rejected after background+normal saturation: %v", err)
		}
	})

	t.Run("withdrawing a queued urgent frame restores urgent capacity", func(t *testing.T) {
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
		defer func() {
			stopRun()
			close(blocking.release)
			<-runDone
		}()

		// Park the writer on one in-flight frame.
		if err := writer.EnqueueControl(newTestMessage(t, protocolsession.MessageListChildren, 1, []byte{0xa0}), nil); err != nil {
			t.Fatal(err)
		}
		<-blocking.started

		// Fill Urgent to cap - 1, then queue one cancelable Urgent SendControl.
		for i := range protocolsession.UrgentControlQueueFrameLimit - 1 {
			if err := writer.EnqueueControl(newTestMessage(t, protocolsession.MessageLaneAttach, byte(i+1), []byte{0xa0}), nil); err != nil {
				t.Fatalf("enqueue urgent %d: %v", i, err)
			}
		}
		urgentCtx, cancelUrgent := context.WithCancel(context.Background())
		urgentErrCh := make(chan error, 1)
		go func() {
			urgentErrCh <- writer.SendControl(urgentCtx, newTestMessage(t, protocolsession.MessageLaneAttach, 99, []byte{0xa0}), nil)
		}()
		for {
			writer.mu.Lock()
			urgentQueued := writer.queue.controlUsage[controlPriorityUrgent].frames
			writer.mu.Unlock()
			if urgentQueued == protocolsession.UrgentControlQueueFrameLimit {
				break
			}
			time.Sleep(time.Millisecond)
		}
		probe := newTestMessage(t, protocolsession.MessagePeerPathControl, 0, []byte{0xa0})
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

	t.Run("withdrawing a queued background frame restores background sub-cap", func(t *testing.T) {
		base, peer := newMemoryChannelPair()
		defer base.Close()
		defer peer.Close()

		writer, err := New(base, &passThroughSealer{})
		if err != nil {
			t.Fatal(err)
		}
		var last *writeEntry
		for i := range protocolsession.BackgroundControlQueueFrameLimit {
			last, err = writer.enqueue(
				writeClassControl,
				newTestMessage(t, protocolsession.MessagePeerCandidate, byte(i%200+1), []byte{0xa0}),
				nil,
			)
			if err != nil {
				t.Fatalf("enqueue background %d: %v", i, err)
			}
		}
		probe := newTestMessage(t, protocolsession.MessagePeerCandidate, 205, []byte{0xa0})
		if err := writer.EnqueueControl(probe, nil); !errors.Is(err, protocolsession.ErrControlQueueFull) {
			t.Fatalf("background probe while full err=%v, want ErrControlQueueFull", err)
		}
		if err := writer.cancelQueuedOrLeaveInFlight(last, context.Canceled); !errors.Is(err, context.Canceled) || !protocolsession.IsNotSent(err) {
			t.Fatalf("canceled queued background err=%v, want MarkNotSent(context.Canceled)", err)
		}
		if err := writer.EnqueueControl(probe, nil); err != nil {
			t.Fatalf("background enqueue after withdrawal failed: %v", err)
		}
	})
}
