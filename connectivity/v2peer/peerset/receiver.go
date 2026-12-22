package peerset

import (
	"context"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// ReceiverLaneSession supplies both negotiation-time lane admission and
// post-admission lane ownership so direct paths always supervise admitted
// lanes through the session rather than negotiation attempt lifetimes.
type ReceiverLaneSession interface {
	v2peer.ReceiverLaneSession
	ContentLaneOwner
}

type ReceiverConfig struct {
	Trace      diagnostics.Sink
	Purpose    v2signal.ConnectionPurpose
	Factory    *v2peer.ReceiverFactory
	Signaling  v2peer.ReceiverSignaling
	Lanes      ReceiverLaneSession
	Demand     Demand
	WavePolicy WavePolicy
}

func receiverSessionID(lanes v2peer.ReceiverLaneSession) protocolsession.ProtocolSessionID {
	if session, ok := lanes.(interface {
		ProtocolSessionID() protocolsession.ProtocolSessionID
	}); ok {
		return session.ProtocolSessionID()
	}
	return protocolsession.ProtocolSessionID{}
}

func (owner *PeerSet) openDirect(ctx context.Context, receiver ReceiverConfig) (*Path, error) {
	if receiver.Factory == nil || receiver.Lanes == nil {
		return nil, ErrConfig
	}
	sessionID := receiverSessionID(receiver.Lanes)
	var controls PeerPathControlSender
	if session, ok := receiver.Lanes.(PeerPathControlSender); ok {
		controls = session
	}
	pathConfig := PathConfig{Trace: receiver.Trace, Purpose: receiver.Purpose, SessionID: sessionID, Demand: receiver.Demand, WavePolicy: receiver.WavePolicy,
		Native: receiver.Factory.NativeConnectivity(), Controls: controls, Content: receiver.Lanes,
		attemptBudget: receiver.Factory.AttemptBudget(nativepeer.PermitLifetime),
		Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
			return receiver.Factory.StartBinding(ctx, receiver.Signaling, receiver.Lanes, binding)
		},
	}
	if receiver.Purpose == v2signal.ThroughputExploration {
		pathConfig.Budget = NewBudget(owner.config.Clock.Now())
		pathConfig.WavePolicy = WaveSingleStrict
	}
	if receiver.Factory.NativeConnectivity() != nil {
		pathConfig.Prepare = receiver.prepare
	}
	return owner.Open(ctx, pathConfig)
}

func (receiver ReceiverConfig) prepare(ctx context.Context, binding v2signal.Binding, queueWait time.Duration) (PreparedStarter, error) {
	prepared, err := receiver.Factory.PrepareBinding(ctx, receiver.Lanes, binding, queueWait)
	if err != nil {
		return PreparedStarter{}, err
	}
	return PreparedStarter{
		Close:               prepared.Close,
		NetworkGenerationID: prepared.NetworkGenerationID(),
		Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
			return receiver.Factory.StartPreparedBinding(ctx, receiver.Signaling, receiver.Lanes, binding, prepared)
		},
	}, nil
}
