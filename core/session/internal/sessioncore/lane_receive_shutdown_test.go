package sessioncore

import (
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// A transport may need one more queue slot before it can publish EOF.
// Physical cleanup remains gated separately to catch premature completion.
type pendingFinalFrameChannel struct {
	*memoryChannel
	publish   chan struct{}
	published chan struct{}
	release   chan struct{}
	t         *testing.T
}

func newPendingFinalFrameChannel(t *testing.T) *pendingFinalFrameChannel {
	base, peer := newMemoryChannelPair()
	t.Cleanup(func() { _ = peer.Close() })
	base.pipe.inbox[base.index] = make(chan framechannel.Frame, 1)
	return &pendingFinalFrameChannel{
		memoryChannel: base, publish: make(chan struct{}),
		published: make(chan struct{}), release: make(chan struct{}), t: t,
	}
}

func (c *pendingFinalFrameChannel) Close() error {
	<-c.publish
	queue := c.pipe.inbox[c.index]
	queue <- framechannel.Frame("ordinary")
	select {
	case queue <- framechannel.Frame("terminal"):
	case <-time.After(time.Second):
		c.t.Error("terminal delivery blocked after the reader stopped")
	}
	err := c.memoryChannel.Close()
	close(c.published)
	<-c.release
	return err
}

func TestLaneShutdownDrainsAfterReceiveOwnershipEnds(t *testing.T) {
	for _, scenario := range []string{"local close", "sibling terminal", "unstarted"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, initial := newUnstartedRuntime(t, protocolsession.RoleReceiver)
			channel := newPendingFinalFrameChannel(t)
			lane, err := runtime.lanes.add(session.LaneIdentity{ID: 2, Epoch: 1}, channel, permissiveInboundAuthenticator(), false)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "unstarted" {
				go runtime.AbortBeforeStart()
			} else {
				sibling := runtime.lanes.active[runtime.initial.ID]
				runtime.Start()
				if scenario == "sibling terminal" {
					frame := sealTestInboundFrame(t, runtime, sibling, newTestSessionStoppedMessage(t))
					initial.pipe.inbox[initial.index] <- frame
				} else {
					runtime.BeginClose()
				}
				// No ordinary pump read can accidentally free the required slot.
				<-lane.retired
			}
			close(channel.publish)
			<-channel.published
			select {
			case <-runtime.Done():
				t.Error("runtime completed before physical close returned")
			default:
			}
			close(channel.release)
			<-runtime.Done()
			if calls := channel.recvCalls.Load(); calls != 1 {
				t.Errorf("receive subscriptions = %d, want one", calls)
			}
			if scenario == "sibling terminal" && !errors.Is(runtime.Err(), protocolsession.ErrPeerSessionTerminal) {
				t.Errorf("lost peer terminal: %v", runtime.Err())
			}
		})
	}
}

func TestCandidateDiscardDrainsPendingFinalFrame(t *testing.T) {
	for _, stage := range []string{"before handshake", "after subscribing", "after receive handoff"} {
		t.Run(stage, func(t *testing.T) {
			channel := newPendingFinalFrameChannel(t)
			candidate := NewCandidate(channel)
			switch stage {
			case "after subscribing":
				_ = candidate.Recv()
			case "after receive handoff":
				candidate = NewCandidateWithReceive(channel, channel.Recv())
			}
			close(channel.publish)
			close(channel.release)
			candidate.Discard()
			candidate.Discard()
			if channel.State() != framechannel.Closed {
				t.Fatal("discard left the candidate open")
			}
			if calls := channel.recvCalls.Load(); calls != 1 {
				t.Errorf("receive subscriptions = %d, want one", calls)
			}
		})
	}
}
