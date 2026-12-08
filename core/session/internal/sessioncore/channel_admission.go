package sessioncore

import (
	"context"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// Some transports reserve provisional resources before E2E authentication.
// Only the authenticator can authorize retaining them; byte traffic is no proof.
type channelAdmissionConfirmer interface {
	ConfirmAdmission(context.Context) error
}

func ConfirmChannelAdmission(ctx context.Context, channel protocolsession.FrameChannel) error {
	if admission, ok := framechannel.Resolve[channelAdmissionConfirmer](channel); ok {
		return admission.ConfirmAdmission(ctx)
	}
	return nil
}

type HandedOffChannel struct {
	protocolsession.FrameChannel
	receive <-chan framechannel.Frame
}

func HandOff(channel protocolsession.FrameChannel, receive <-chan framechannel.Frame) *HandedOffChannel {
	return &HandedOffChannel{FrameChannel: channel, receive: receive}
}

func (channel *HandedOffChannel) Recv() <-chan framechannel.Frame { return channel.receive }

func (channel *HandedOffChannel) Unwrap() framechannel.Channel {
	if channel == nil {
		return nil
	}
	return channel.FrameChannel
}

// ClassifyLaneWait is restricted to progress deadlines; ordinary failures retain
// their original semantics even when a relay has recently reported congestion.
func (runtime *Runtime) ClassifyLaneWait(identity session.LaneIdentity, cause error) error {
	selected, err := runtime.lanes.selectLane(&identity)
	if err != nil {
		return cause
	}
	return framechannel.WithCapacityWait(selected.channel, cause)
}

func ReceiveHandshake(ctx context.Context, receive <-chan framechannel.Frame) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case frame, ok := <-receive:
		if !ok || len(frame) == 0 {
			return nil, session.ErrHandshake
		}
		return append([]byte(nil), frame...), nil
	}
}
