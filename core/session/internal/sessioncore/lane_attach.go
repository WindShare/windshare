package sessioncore

import (
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"io"
	"sync"
)

const (
	LaneGrantQueueLimit = 64
	laneNonceAttempts   = 4
)

// Candidate keeps a single subscription and close authority across the
// handshake, installation and eventual lane teardown.
type Candidate struct {
	protocolsession.FrameChannel
	subscribe sync.Once
	receive   <-chan framechannel.Frame
	closeOnce sync.Once
	closeErr  error
}

func NewCandidate(channel protocolsession.FrameChannel) *Candidate {
	if owner, ok := channel.(*Candidate); ok {
		return owner
	}
	return &Candidate{FrameChannel: channel}
}

func NewCandidateWithReceive(
	channel protocolsession.FrameChannel,
	receive <-chan framechannel.Frame,
) *Candidate {
	if owner, ok := channel.(*Candidate); ok {
		return owner
	}
	return &Candidate{FrameChannel: channel, receive: receive}
}

func (owner *Candidate) Recv() <-chan framechannel.Frame {
	owner.subscribe.Do(func() {
		if owner.receive == nil {
			owner.receive = owner.FrameChannel.Recv()
		}
	})
	return owner.receive
}

// Discard ends a failed admission after the handshake reader has stopped.
// Refused admission must not start a fresh transport subscription during cleanup.
func (owner *Candidate) Discard() {
	owner.closeOnce.Do(func() {
		owner.subscribe.Do(func() {})
		if owner.receive == nil {
			owner.closeErr = owner.FrameChannel.Close()
			return
		}
		owner.closeErr = framechannel.CloseAndDrain(HandOff(owner.FrameChannel, owner.receive))
	})
}

func (owner *Candidate) Unwrap() framechannel.Channel {
	if owner == nil {
		return nil
	}
	return owner.FrameChannel
}

func (owner *Candidate) Close() error {
	owner.closeOnce.Do(func() { owner.closeErr = owner.FrameChannel.Close() })
	return owner.closeErr
}

func ReadNonzeroLaneNonce(source io.Reader, size int) ([]byte, error) {
	for range laneNonceAttempts {
		value := make([]byte, size)
		if _, err := io.ReadFull(source, value); err != nil {
			return nil, err
		}
		if nonzeroBytes(value) {
			return value, nil
		}
	}
	return nil, session.ErrRuntimeConfig
}

func nonzeroBytes(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return true
		}
	}
	return false
}
