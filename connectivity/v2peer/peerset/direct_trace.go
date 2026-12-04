package peerset

import (
	"errors"

	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const (
	directEventAdmitted = "direct_path_admitted"
	directEventClosed   = "direct_path_closed"

	directReasonContentStalled     = "content_stalled"
	directReasonLaneLost           = "lane_lost"
	directReasonNetworkChanged     = "network_changed"
	directReasonOwnerClosed        = "owner_closed"
	directReasonPathRetired        = "path_retired"
	directReasonPrewarmExpired     = "prewarm_expired"
	directReasonRestartRequested   = "restart_requested"
	directReasonSessionUnavailable = "session_unavailable"
	directReasonSessionUnsafe      = "session_unsafe"
)

// traceDirectPath links direct path recovery identities with session lane
// ownership so -trace correlates native_connectivity and lane_settlement
// without pushing transport diagnostics into Path.Result().
func (p *Path) traceDirectPath(event string, binding v2signal.Binding, lane session.LaneIdentity, reason string) {
	if !p.config.Trace.Enabled() {
		return
	}
	fields := diag.Fields{
		"purpose":          diag.Text(binding.Purpose.String()),
		"attempt_sequence": diag.Uint(binding.AttemptSequence),
	}
	if reason != "" {
		fields["reason"] = diag.Text(reason)
	}
	correlation := diag.Fields{}
	if p.key.session != (protocolsession.ProtocolSessionID{}) {
		correlation["protocol_session_id"] = diag.Identity(p.key.session[:])
	}
	if binding.PeerPathID != (v2signal.PeerPathID{}) {
		correlation["peer_path_id"] = diag.Identity(binding.PeerPathID[:])
		if binding.AttemptID != (v2signal.AttemptID{}) {
			correlation["peer_attempt_id"] = diag.Identity(binding.AttemptID[:])
		}
	}
	if lane.ID != 0 {
		correlation["lane_id"] = diag.Number(float64(lane.ID))
		correlation["lane_epoch"] = diag.Number(float64(lane.Epoch))
	}
	record := diag.New(event, fields)
	if len(correlation) > 0 {
		record = record.Correlate(correlation)
	}
	p.config.Trace.Emit(record)
}

func (p *Path) directRestartReason(cause error) string {
	switch {
	case errors.Is(cause, errContentRouteExhausted):
		return directReasonContentStalled
	case errors.Is(cause, errNetworkGenerationReplaced):
		p.mu.Lock()
		retired := p.retired
		p.mu.Unlock()
		if retired || (p.config.Native != nil && p.config.Native.Retired([16]byte(p.key.session), p.key.path)) {
			return directReasonPathRetired
		}
		return directReasonNetworkChanged
	default:
		return directReasonRestartRequested
	}
}

func directOutcomeCloseReason(outcome v2peer.ReceiverAttemptOutcome) string {
	if outcome.RequiresSessionClose() {
		return directReasonSessionUnsafe
	}
	return directReasonSessionUnavailable
}

func reconcileDirectCloseReason(result Result, reason string) string {
	outcome, ok := result.AttemptOutcome()
	if !ok {
		return reason
	}
	switch outcome.Disposition() {
	case v2peer.ReceiverDispositionSessionUnsafe:
		return directReasonSessionUnsafe
	case v2peer.ReceiverDispositionSessionUnavailable:
		if !result.Stopped {
			return directReasonSessionUnavailable
		}
	}
	return reason
}
