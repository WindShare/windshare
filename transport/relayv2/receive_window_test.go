package relayv2

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/channeltest"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2/internal/receiveledger"
)

func TestReceiveWindowTransfersFrameOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := newTestLink(t.Context(), newScriptedSocket(), true)
		defer link.stop(nil)
		channel := link.installFixed(relaySessionID(81))
		channeltest.CheckReceiveOwnership(t, channel, func(frame framechannel.Frame) error {
			return channel.deliver(frame)
		})
	})
}

func TestBothRolesCoalesceConsumptionUntilWriterIsAvailable(t *testing.T) {
	const burstFrames = 16
	for _, fixed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			link := newTestLink(t.Context(), newScriptedSocket(), fixed)
			defer link.stop(nil)
			channel := link.installFixed(relaySessionID(81))
			var frames, wireBytes uint64
			// Leave the writer unavailable while the consumer drains each burst.
			// The next writer turn must report one cumulative prefix, not replay
			// a separate queued control for every handoff.
			for range 2 {
				for index := range burstFrames {
					payload := make([]byte, index+1)
					frames++
					wireBytes += uint64(len(payload) + v2.OpaqueRouteHeaderBytes)
					if err := channel.deliver(payload); err != nil {
						t.Fatal(err)
					}
				}
				if encoded, _, err := link.receives.take(); err != nil || encoded != nil {
					t.Fatal("arrival acknowledged application-owned storage", err)
				}
				for range burstFrames {
					<-channel.Recv()
				}
				synctest.Wait()
				encoded, _, err := link.receives.take()
				if err != nil {
					t.Fatal(err)
				}
				feedback, err := v2.ParseDeliveryConsumed(encoded)
				if err != nil || feedback.TotalFrames != frames || feedback.TotalEncodedBytes != wireBytes {
					t.Fatal("cumulative consumption", feedback, err)
				}
				if extra, _, err := link.receives.take(); err != nil || extra != nil {
					t.Fatal("one handoff generated duplicate controls", err)
				}
			}
		})
	}
}

func TestConnectionReceiveCapacityIsSharedAcrossSessions(t *testing.T) {
	for _, capacity := range []v2.ReceiveCapacity{
		{Frames: 4, EncodedBytes: 1024},
		{Frames: 16, EncodedBytes: 4 * (v2.OpaqueRouteHeaderBytes + 1)},
	} {
		synctest.Test(t, func(t *testing.T) {
			link, err := newLink(t.Context(), newScriptedSocket(), false, DialOptions{ReceiveCapacity: capacity})
			if err != nil {
				t.Fatal(err)
			}
			defer link.stop(nil)
			first := link.installFixed(relaySessionID(82))
			second := link.installFixed(relaySessionID(83))
			for range 2 {
				if err := first.deliver([]byte{1}); err != nil {
					t.Fatal(err)
				}
				if err := second.deliver([]byte{2}); err != nil {
					t.Fatal(err)
				}
			}
			if err := second.deliver([]byte{3}); !errors.Is(err, receiveledger.ErrCapacity) {
				t.Fatal(err)
			}
			<-first.Recv()
			synctest.Wait()
			if err := second.deliver([]byte{3}); !errors.Is(err, receiveledger.ErrCapacity) {
				t.Fatal("local handoff refunded unreported capacity", err)
			}
			feedback, _, err := link.receives.take()
			if err != nil || feedback == nil {
				t.Fatal("small window stranded consumption", err)
			}
			if err := second.deliver([]byte{3}); err != nil {
				t.Fatal("reported capacity was not reusable", err)
			}
		})
	}
}

func TestSettlementWaitsForQueueReleaseAndPreservesSibling(t *testing.T) {
	for _, discard := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			socket := newScriptedSocket()
			link := newTestLink(t.Context(), socket, false)
			defer link.stop(nil)
			channel := link.installFixed(relaySessionID(84))
			sibling := installGrantedChannel(link, relaySessionID(85))
			link.start()
			respondOpaque(t, socket, channel.id, []byte{1})
			respondOpaque(t, socket, channel.id, []byte{2})
			notice, _ := (v2.SettlementNotice{RelaySessionID: channel.id, TotalFrames: 2,
				TotalEncodedBytes: 2 * (v2.OpaqueRouteHeaderBytes + 1)}).MarshalBinary()
			socket.respond(notice)
			synctest.Wait()
			if len(socket.writes) != 0 {
				t.Fatal("notice acknowledged queued application work")
			}
			if discard {
				if err := channel.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, want := range []byte{1, 2} {
					if frame := <-channel.Recv(); len(frame) != 1 || frame[0] != want {
						t.Fatal(frame)
					}
				}
				if _, open := <-channel.Recv(); open {
					t.Fatal("retired stream remained open")
				}
			}
			synctest.Wait()
			// Handoffs can wake the writer before the retiring worker finishes.
			// Their consumed prefixes may precede, but never follow, settlement.
			var consumed uint64
			for len(socket.writes) > 1 {
				feedback, err := v2.ParseDeliveryConsumed(assertWriteMagic(t, socket, v2.DeliveryConsumedMagic))
				if err != nil || discard || feedback.RelaySessionID != channel.id ||
					feedback.TotalFrames <= consumed || feedback.TotalFrames > 2 ||
					feedback.TotalEncodedBytes != feedback.TotalFrames*(v2.OpaqueRouteHeaderBytes+1) {
					t.Fatal("invalid consumption before settlement", feedback, err)
				}
				consumed = feedback.TotalFrames
			}
			ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
			if err != nil || ack.RelaySessionID != channel.id || ack.TotalFrames != 2 || ack.TotalEncodedBytes != 42 {
				t.Fatal(ack, err)
			}
			if err := sibling.Send(t.Context(), []byte("healthy")); err != nil {
				t.Fatal(err)
			}
			assertOpaqueWrite(t, socket, sibling.id, "healthy")
			socket.respond(notice)
			synctest.Wait()
			if len(socket.writes) != 0 {
				t.Fatal("duplicate recreated settled metadata")
			}
			if channel.State() != framechannel.Closed || sibling.State() != framechannel.Open {
				t.Fatal("wrong retirement scope")
			}
		})
	}
}

func TestLocalRetirementAccountsLateFramesUntilFrozenNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		defer link.stop(nil)
		channel := link.installFixed(relaySessionID(86))
		link.start()
		respondOpaque(t, socket, channel.id, []byte{1})
		synctest.Wait()
		_ = channel.Close()
		respondOpaque(t, socket, channel.id, []byte{2})
		notice, _ := (v2.SettlementNotice{RelaySessionID: channel.id, TotalFrames: 2,
			TotalEncodedBytes: 2 * (v2.OpaqueRouteHeaderBytes + 1)}).MarshalBinary()
		socket.respond(notice)
		synctest.Wait()
		ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
		if err != nil || ack.TotalFrames != 2 {
			t.Fatal(ack, err)
		}
		if len(socket.writes) != 0 {
			t.Fatal("discard was reported as consumption")
		}
		link.receives.mu.Lock()
		usage := link.receives.ledger.Usage()
		link.receives.mu.Unlock()
		if usage != (receiveledger.Usage{}) {
			t.Fatal("settlement retained resources", usage)
		}
		if err := channel.deliver([]byte{3}); !errors.Is(err, receiveledger.ErrSession) {
			t.Fatal("stale flow recreated accounting", err)
		}
	})
}

func TestReceiverOwnerCloseReleasesIdleRetiredConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := newTestLink(t.Context(), newScriptedSocket(), true)
		channel := link.installFixed(relaySessionID(87))
		if err := channel.deliver([]byte{1}); err != nil {
			t.Fatal(err)
		}
		link.stop(ErrClosed)
		connection := &ReceiverConnection{link: link, channel: channel}
		if err := connection.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-channel.receive.done:
		default:
			t.Fatal("owner retained delivery worker")
		}
		if late := link.installFixed(relaySessionID(88)); late != nil {
			t.Fatal("closed link opened receive flow")
		}
	})
}

func TestUnacceptedChannelSettlesImmediatelyAndPreservesSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLinkWithLifecycleStream(t.Context(), socket, false, DefaultLifecycleObservationCapacity)
		defer link.stop(nil)
		sender := &SenderConnection{link: link}
		firstID := relaySessionID(91)
		siblingID := relaySessionID(92)
		link.start()

		grantReceiverCredit(t, socket, firstID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, firstID, []byte{1})
		respondOpaque(t, socket, firstID, []byte{2})
		grantReceiverCredit(t, socket, siblingID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, siblingID, []byte("hello"))
		synctest.Wait()

		link.channelMu.Lock()
		firstChannel := link.channels[firstID]
		link.channelMu.Unlock()
		if firstChannel == nil {
			t.Fatal("missing queued unaccepted channel")
		}

		firstTotalBytes := uint64(2 * (v2.OpaqueRouteHeaderBytes + 1))
		notice, err := (v2.SettlementNotice{
			RelaySessionID:    firstID,
			TotalFrames:       2,
			TotalEncodedBytes: firstTotalBytes,
		}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(notice)
		synctest.Wait()

		// Settlement must complete immediately without waiting for Accept, and
		// discarded frames must never be reported as consumed.
		ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
		if err != nil || ack.RelaySessionID != firstID || ack.TotalFrames != 2 || ack.TotalEncodedBytes != firstTotalBytes {
			t.Fatalf("unaccepted settlement ack = %+v, err = %v", ack, err)
		}
		if len(socket.writes) != 0 {
			t.Fatalf("unexpected extra writes after unaccepted settlement: %d", len(socket.writes))
		}
		link.receives.mu.Lock()
		usage := link.receives.ledger.Usage()
		link.receives.mu.Unlock()
		siblingFrameBytes := uint64(v2.OpaqueRouteHeaderBytes + len("hello"))
		wantUsage := receiveledger.Usage{
			Held:             receiveledger.Counts{Frames: 1, EncodedBytes: siblingFrameBytes},
			Outstanding:      receiveledger.Counts{Frames: 1, EncodedBytes: siblingFrameBytes},
			RetainedSessions: 1,
		}
		if usage != wantUsage {
			t.Fatalf("ledger usage after unaccepted settlement = %+v, want %+v", usage, wantUsage)
		}
		link.channelMu.Lock()
		_, firstMapped := link.channels[firstID]
		_, siblingMapped := link.channels[siblingID]
		firstOwnership := firstChannel.ownership
		pendingAccepts := len(link.acceptQueue)
		link.channelMu.Unlock()
		if firstMapped || !siblingMapped || firstOwnership != ownershipDiscarded || pendingAccepts != 1 {
			t.Fatalf("channel state after unaccepted settlement: first=%t sibling=%t ownership=%d pending=%d",
				firstMapped, siblingMapped, firstOwnership, pendingAccepts)
		}
		retired := waitLifecycleTrace(t, sender.LifecycleTrace(), LifecycleRetired)
		if retired.RelaySessionID != firstID || retired.RetirementSource != LifecycleRetirementRelaySession ||
			retired.Cause != LifecycleCauseSessionRetired {
			t.Fatalf("unexpected unaccepted retirement trace: %+v", retired)
		}

		// Duplicate settlement notice remains an idempotent no-op.
		socket.respond(notice)
		synctest.Wait()
		if len(socket.writes) != 0 {
			t.Fatalf("duplicate notice wrote %d frames", len(socket.writes))
		}

		// The sibling queued behind the retired channel accepts and exchanges frames normally.
		sibling, err := sender.Accept(t.Context())
		if err != nil || sibling.RelaySessionID() != siblingID || sibling.State() != framechannel.Open {
			t.Fatalf("sibling accept = %v (state=%v), err = %v", sibling, sibling.State(), err)
		}
		if frame := <-sibling.Recv(); string(frame) != "hello" {
			t.Fatalf("sibling frame = %q", frame)
		}
		synctest.Wait()
		consumed, err := v2.ParseDeliveryConsumed(assertWriteMagic(t, socket, v2.DeliveryConsumedMagic))
		if err != nil || consumed.RelaySessionID != siblingID || consumed.TotalFrames != 1 {
			t.Fatalf("sibling delivery consumed = %+v, err = %v", consumed, err)
		}
		if err := sibling.Send(t.Context(), []byte("world")); err != nil {
			t.Fatal(err)
		}
		assertOpaqueWrite(t, socket, siblingID, "world")
	})
}

func TestAcceptedChannelStillPreservesFramesOnRemoteSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		defer link.stop(nil)
		sender := &SenderConnection{link: link}
		sessionID := relaySessionID(93)
		link.start()

		grantReceiverCredit(t, socket, sessionID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, sessionID, []byte{1})
		channel, err := sender.Accept(t.Context())
		if err != nil || channel.RelaySessionID() != sessionID {
			t.Fatalf("accept = %v, err = %v", channel, err)
		}

		respondOpaque(t, socket, sessionID, []byte{2})
		notice, err := (v2.SettlementNotice{
			RelaySessionID:    sessionID,
			TotalFrames:       2,
			TotalEncodedBytes: 2 * (v2.OpaqueRouteHeaderBytes + 1),
		}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(notice)
		synctest.Wait()
		if len(socket.writes) != 0 {
			t.Fatal("remote settlement discarded unread frames of an accepted channel")
		}
		for _, want := range []byte{1, 2} {
			if frame := <-channel.Recv(); len(frame) != 1 || frame[0] != want {
				t.Fatalf("accepted frame = %v, want [%d]", frame, want)
			}
		}
		if _, open := <-channel.Recv(); open {
			t.Fatal("retired accepted stream remained open")
		}
		synctest.Wait()
		for len(socket.writes) > 1 {
			assertWriteMagic(t, socket, v2.DeliveryConsumedMagic)
		}
		ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
		if err != nil || ack.RelaySessionID != sessionID || ack.TotalFrames != 2 {
			t.Fatalf("accepted settlement ack = %+v, err = %v", ack, err)
		}
	})
}

func TestRetiredUnacceptedBurstDoesNotOverflowAcceptQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		defer link.stop(nil)
		sender := &SenderConnection{link: link}
		link.start()

		for index := range maxPendingAcceptChannels + 8 {
			var id v2.RelaySessionID
			id[0] = byte(index + 1)
			id[1] = byte((index + 1) >> 8)
			grantReceiverCredit(t, socket, id, v2.SenderWindowFrames, v2.SenderWindowBytes)
			respondOpaque(t, socket, id, []byte{1})
			notice, err := (v2.SettlementNotice{
				RelaySessionID:    id,
				TotalFrames:       1,
				TotalEncodedBytes: v2.OpaqueRouteHeaderBytes + 1,
			}).MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			socket.respond(notice)
			synctest.Wait()
			ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
			if err != nil || ack.RelaySessionID != id || ack.TotalFrames != 1 {
				t.Fatalf("burst session %d settlement = %+v, err = %v", index, ack, err)
			}
		}

		liveID := relaySessionID(250)
		grantReceiverCredit(t, socket, liveID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, liveID, []byte("live"))
		channel, err := sender.Accept(t.Context())
		if err != nil || channel.RelaySessionID() != liveID || channel.State() != framechannel.Open {
			t.Fatalf("live accept after retired burst = %v, err = %v", channel, err)
		}
		if frame := <-channel.Recv(); string(frame) != "live" {
			t.Fatalf("live frame = %q", frame)
		}
	})
}

func TestLinkFailureDiscardsUnacceptedChannelImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		sender := &SenderConnection{link: link}
		sessionID := relaySessionID(94)
		link.start()

		grantReceiverCredit(t, socket, sessionID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, sessionID, []byte{1})
		synctest.Wait()
		link.channelMu.Lock()
		channel := link.channels[sessionID]
		link.channelMu.Unlock()
		if channel == nil {
			t.Fatal("missing unaccepted channel")
		}

		link.stop(ErrClosed)
		synctest.Wait()
		select {
		case <-channel.receive.done:
		default:
			t.Fatal("link failure retained unaccepted receive worker")
		}
		if _, err := sender.Accept(t.Context()); !errors.Is(err, ErrClosed) {
			t.Fatalf("Accept after link failure = %v, want ErrClosed", err)
		}
		link.channelMu.Lock()
		ownership := channel.ownership
		link.channelMu.Unlock()
		if ownership != ownershipDiscarded {
			t.Fatalf("link failure unaccepted ownership = %d, want %d", ownership, ownershipDiscarded)
		}
	})
}

func TestUnacceptedMiddleAndZeroFrameRetirementPreserveAcceptOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		defer link.stop(nil)
		sender := &SenderConnection{link: link}
		firstID := relaySessionID(95)
		middleID := relaySessionID(96)
		lastID := relaySessionID(97)
		pendingID := relaySessionID(98)
		link.start()

		grantReceiverCredit(t, socket, firstID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, firstID, []byte("first"))
		grantReceiverCredit(t, socket, middleID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, middleID, []byte("middle"))
		grantReceiverCredit(t, socket, lastID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		respondOpaque(t, socket, lastID, []byte("last"))
		grantReceiverCredit(t, socket, pendingID, v2.SenderWindowFrames, v2.SenderWindowBytes)
		synctest.Wait()

		link.channelMu.Lock()
		middleChannel := link.channels[middleID]
		pendingChannel := link.channels[pendingID]
		link.channelMu.Unlock()
		if middleChannel == nil || pendingChannel == nil {
			t.Fatal("missing unaccepted channels")
		}

		middleNotice, err := (v2.SettlementNotice{
			RelaySessionID:    middleID,
			TotalFrames:       1,
			TotalEncodedBytes: uint64(v2.OpaqueRouteHeaderBytes + len("middle")),
		}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		pendingNotice, err := (v2.SettlementNotice{RelaySessionID: pendingID}).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		socket.respond(middleNotice)
		socket.respond(pendingNotice)
		synctest.Wait()

		settled := make(map[v2.RelaySessionID]v2.SettlementAck, 2)
		for range 2 {
			ack, err := v2.ParseSettlementAck(assertWriteMagic(t, socket, v2.SettlementAckMagic))
			if err != nil {
				t.Fatal(err)
			}
			settled[ack.RelaySessionID] = ack
		}
		if settled[middleID].TotalFrames != 1 || settled[pendingID].TotalFrames != 0 || settled[pendingID].TotalEncodedBytes != 0 {
			t.Fatalf("unexpected settlements = %+v", settled)
		}

		link.channelMu.Lock()
		middleOwnership := middleChannel.ownership
		pendingOwnership := pendingChannel.ownership
		pendingAccepts := len(link.acceptQueue)
		link.channelMu.Unlock()
		if middleOwnership != ownershipDiscarded || pendingOwnership != ownershipDiscarded || pendingAccepts != 2 {
			t.Fatalf("post-retirement state: middle=%d pending=%d queued=%d",
				middleOwnership, pendingOwnership, pendingAccepts)
		}

		first, err := sender.Accept(t.Context())
		if err != nil || first.RelaySessionID() != firstID || string(<-first.Recv()) != "first" {
			t.Fatalf("first accept = %v, err = %v", first, err)
		}
		last, err := sender.Accept(t.Context())
		if err != nil || last.RelaySessionID() != lastID || string(<-last.Recv()) != "last" {
			t.Fatalf("last accept = %v, err = %v", last, err)
		}
	})
}

func TestConcurrentAcceptCancellationPreservesWakeup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket()
		link := newTestLink(t.Context(), socket, false)
		defer link.stop(nil)
		sender := &SenderConnection{link: link}
		link.start()

		type acceptResult struct {
			channel *Channel
			err     error
		}
		for round := range 64 {
			var sessionID v2.RelaySessionID
			sessionID[0] = byte(round + 1)
			sessionID[1] = 0xAA

			cancelCtx, cancelFirst := context.WithCancel(t.Context())
			siblingCtx, cancelSibling := context.WithCancel(t.Context())
			firstDone := make(chan acceptResult, 1)
			secondDone := make(chan acceptResult, 1)
			go func() {
				ch, err := sender.Accept(cancelCtx)
				firstDone <- acceptResult{channel: ch, err: err}
			}()
			go func() {
				ch, err := sender.Accept(siblingCtx)
				secondDone <- acceptResult{channel: ch, err: err}
			}()
			grantReceiverCredit(t, socket, sessionID, v2.SenderWindowFrames, v2.SenderWindowBytes)
			synctest.Wait()

			// Make the queued channel and cancellation ready together before either
			// parked Accept waiter runs. Even when the canceled waiter consumes the
			// coalesced acceptWake token, the live sibling must still wake and claim it.
			link.channelMu.Lock()
			candidate := link.channels[sessionID]
			link.channelMu.Unlock()
			if candidate == nil || !link.announceChannel(candidate) {
				t.Fatalf("round %d failed to queue channel", round)
			}
			cancelFirst()
			synctest.Wait()

			var accepted *Channel
			select {
			case res := <-firstDone:
				if res.err == nil {
					accepted = res.channel
				} else if !errors.Is(res.err, context.Canceled) {
					t.Fatalf("round %d canceled accept err = %v", round, res.err)
				}
			default:
				t.Fatalf("round %d canceled accept did not return", round)
			}
			if accepted == nil {
				select {
				case res := <-secondDone:
					if res.err != nil || res.channel == nil {
						t.Fatalf("round %d sibling accept = %v, err = %v", round, res.channel, res.err)
					}
					accepted = res.channel
				default:
					t.Fatalf("round %d lost acceptWake for sibling caller", round)
				}
				cancelSibling()
			} else {
				cancelSibling()
				synctest.Wait()
				select {
				case res := <-secondDone:
					if !errors.Is(res.err, context.Canceled) {
						t.Fatalf("round %d sibling cleanup err = %v", round, res.err)
					}
				default:
					t.Fatalf("round %d sibling did not exit on cancel", round)
				}
			}
			if accepted.RelaySessionID() != sessionID {
				t.Fatalf("round %d accepted wrong session %v != %v", round, accepted.RelaySessionID(), sessionID)
			}
			respondOpaque(t, socket, sessionID, []byte("ok"))
			if frame := <-accepted.Recv(); string(frame) != "ok" {
				t.Fatalf("round %d frame = %q", round, frame)
			}
		}
	})
}

func respondOpaque(t *testing.T, socket *scriptedSocket, id v2.RelaySessionID, payload []byte) {
	t.Helper()
	wire, err := (v2.OpaqueRoute{RelaySessionID: id, Ciphertext: payload}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.respond(wire)
}
