package humanoutput

import (
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/diagnostics"
)

func formatPeerAttempt(record diagnostics.Record, symbols Symbols) terminalcanvas.Line {
	f := record.Payload()
	stage := f.Get("stage").Text()
	name := "Connection"
	switch f.Get("route").Text() {
	case "direct":
		name = "Direct connection"
	case "turn":
		name = "TURN relay connection"
	}
	status, warning := peerAttemptStatus(f)
	style, symbol := terminalcanvas.StyleMuted, symbols.Path
	if stage == "admitted" {
		style, symbol = terminalcanvas.StyleSuccess, symbols.Success
	}
	if warning {
		style, symbol = terminalcanvas.StyleWarning, symbols.Warning
	}
	message := name + " [" + record.Correlation().Get("peer_attempt_id").Text() + "]: " + status
	return statusLine(symbol, escapedDisplay(message), style)
}

func peerAttemptStatus(f diagnostics.Value) (string, bool) {
	if failure := f.Get("failure"); failure.Present() {
		return "failed. " + failure.Get("message").Text(), true
	}
	switch stage := f.Get("stage").Text(); stage {
	case "negotiation-deadline-armed":
		return "negotiating.", false
	case "negotiation-deadline-expired":
		return "negotiation timed out.", true
	case "datachannel-open":
		return "transport connected; awaiting admission.", false
	case "admission-deadline-armed":
		return "waiting for admission.", false
	case "admission-deadline-expired":
		return "admission timed out.", true
	case "admitted":
		return "connected.", false
	case "admission-response-settled":
		a := f.Get("admission")
		message, warning := "admission accepted.", false
		if a.Get("disposition").Text() == "rejected" {
			message, warning = "admission rejected ("+strings.ReplaceAll(f.Get("rejection").Get("code").Text(), "-", " ")+").", true
			if retry := f.Get("rejection").Get("retry_after_ms").Uint(); retry > 0 {
				message += " Retry after " + strconv.FormatUint(retry, 10) + " ms."
			}
		}
		if a.Get("response_delivery").Text() == "failed" {
			message += " Admission response delivery failed."
			warning = true
		}
		return message, warning
	default:
		return strings.ReplaceAll(stage, "-", " ") + ".", false
	}
}

func formatProtocolOperationFailure(record diagnostics.Record, symbols Symbols) terminalcanvas.Line {
	f := record.Payload()
	message := "Protocol operation " + strings.ReplaceAll(f.Get("request_kind").Text(), "_", " ") + " failed"
	if elapsed := f.Get("operation_elapsed_ms").Uint(); elapsed > 0 {
		message += " after " + FormatElapsed(time.Duration(elapsed)*time.Millisecond)
	}
	c := record.Correlation()
	if lane := c.Get("lane_id"); lane.Present() {
		message += " on lane " + lane.Text() + " epoch " + c.Get("lane_epoch").Text()
	}
	message += " (" + strings.ReplaceAll(f.Get("cause").Text(), "_", " ") + ")."
	return statusLine(symbols.Warning, escapedDisplay(message), terminalcanvas.StyleWarning)
}

func formatReceiverTermination(record diagnostics.Record, symbols Symbols) (terminalcanvas.Line, bool) {
	f := record.Payload()
	disposition := f.Get("disposition").Text()
	// Runtime shutdown is owned and reported by transfer settlement; keep -v
	// free of peer-teardown noise when the share stops or the session recovers.
	if disposition == "session_unavailable" {
		return terminalcanvas.Line{}, false
	}
	if disposition == "session_unsafe" {
		consequence := f.Get("consequence_provenance").Text()
		message := "Peer connection attempt: session aborted."
		if consequence != "" && consequence != "unbound" {
			message = "Peer connection attempt: session aborted (" + strings.ReplaceAll(consequence, "_", " ") + ")."
		}
		return statusLine(symbols.Warning, escapedDisplay(message), terminalcanvas.StyleWarning), true
	}
	// Suppress expected teardown once the transfer itself has begun stopping.
	if localStop := f.Get("local_stop_reason").Text(); localStop != "" && localStop != "none" {
		return terminalcanvas.Line{}, false
	}
	reason, ok := receiverTerminationReason(f)
	if !ok {
		return terminalcanvas.Line{}, false
	}
	return statusLine(symbols.Warning, escapedDisplay("Peer connection attempt: "+reason), terminalcanvas.StyleWarning), true
}

func receiverTerminationReason(f diagnostics.Value) (string, bool) {
	provenance := f.Get("transition_provenance").Text()
	if provenance == "runtime_stopping" {
		return "", false
	}
	switch provenance {
	case "local_negotiation_timeout":
		return "negotiation timed out.", true
	case "local_admission_timeout":
		return "admission timed out.", true
	case "remote_operation_rejected":
		return "rejected by sender.", true
	case "remote_operation_retry":
		return "retry requested by sender.", true
	case "remote_unknown_control", "remote_control_malformed":
		return "invalid signaling control.", true
	case "local_operation_contract", "signaling_adapter_contract":
		return "signaling failed.", true
	case "local_negotiation_failure":
		if reason, ok := receiverCauseClassReason(f.Get("retained_cause_classes")); ok {
			return reason, true
		}
		return "negotiation failed.", true
	}
	return receiverCauseClassReason(f.Get("retained_cause_classes"))
}

func receiverCauseClassReason(classes diagnostics.Value) (string, bool) {
	hasUnknown := false
	for _, element := range classes.Elements() {
		switch element.Text() {
		case "channel_admission":
			return "channel admission failed.", true
		case "negotiation_timeout":
			return "negotiation timed out.", true
		case "admission_timeout":
			return "admission timed out.", true
		case "candidate_limit":
			return "ICE candidate limit exceeded.", true
		case "deadline_exceeded":
			return "timed out.", true
		case "event_capacity":
			return "event queue overflow.", true
		case "configuration":
			return "configuration error.", true
		case "protocol":
			return "protocol error.", true
		case "negotiation":
			return "negotiation failed.", true
		case "operation_missing":
			return "signaling ended unexpectedly.", true
		case "unknown":
			hasUnknown = true
		}
	}
	if hasUnknown {
		return "failed.", true
	}
	return "", false
}
