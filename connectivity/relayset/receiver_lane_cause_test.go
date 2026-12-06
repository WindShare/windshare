package relayset

import (
	"errors"
	"testing"

	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/transport/relayv2"
)

type closedLaneChannel struct {
	protocolsession.FrameChannel
	cause error
}

func (closedLaneChannel) State() framechannel.ChannelState { return framechannel.Closed }
func (c closedLaneChannel) Err() error                     { return c.cause }

// causelessLaneChannel hides Err the way a transport without retirement causes would.
type causelessLaneChannel struct{ protocolsession.FrameChannel }

func (causelessLaneChannel) State() framechannel.ChannelState { return framechannel.Closed }

type laneConnection struct {
	ReceiverConnection
	channel protocolsession.FrameChannel
	err     error
}

func (c laneConnection) Channel() protocolsession.FrameChannel { return c.channel }
func (c laneConnection) Err() error                            { return c.err }

// The relay retires a session when its sender disappears; the shared link only
// records its own failure afterwards, so the lane's cause is the only evidence.
func TestRetiredLaneErrorAttributesClosedChannelCause(t *testing.T) {
	linkFailure := errors.New("link failed")
	for _, test := range []struct {
		name       string
		connection laneConnection
		want       error
	}{
		{"link failure wins", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrSessionRetired}, err: linkFailure}, linkFailure},
		{"channel retirement cause", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrSessionRetired}}, relayv2.ErrSessionRetired},
		{"channel without cause", laneConnection{channel: closedLaneChannel{}}, relayv2.ErrSessionRetired},
		{"channel ingress overflow", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrIngressOverflow}}, relayv2.ErrIngressOverflow},
		{"channel without Err method", laneConnection{channel: causelessLaneChannel{}}, relayv2.ErrSessionRetired},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := retiredLaneError(test.connection); !errors.Is(err, test.want) {
				t.Fatalf("retiredLaneError() = %v, want %v", err, test.want)
			}
		})
	}
}

// Only retryable causes can reach the channel branch in production: the link
// records its own failure (including relayv2.ErrProtocol) before retiring any
// channel, so connection.Err() returns it first, and the only channel-level
// failure the link raises is ErrIngressOverflow. This pins the resulting
// classification, including that a hypothetical channel-level ErrProtocol would
// be terminal (previously every anonymous lane retirement was retryable).
func TestRetiredLaneErrorRetryability(t *testing.T) {
	for _, test := range []struct {
		name       string
		connection laneConnection
		retryable  bool
	}{
		{"session retired", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrSessionRetired}}, true},
		{"ingress overflow", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrIngressOverflow}}, true},
		{"local close without cause", laneConnection{channel: closedLaneChannel{}}, true},
		{"link protocol violation wins", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrSessionRetired}, err: relayv2.ErrProtocol}, false},
		{"channel protocol violation", laneConnection{channel: closedLaneChannel{cause: relayv2.ErrProtocol}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := retiredLaneError(test.connection)
			if got := receiverEndpointRetryable(err); got != test.retryable {
				t.Fatalf("receiverEndpointRetryable(%v) = %v, want %v", err, got, test.retryable)
			}
		})
	}
}
