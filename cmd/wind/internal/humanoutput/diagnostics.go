package humanoutput

import (
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/diagnostics"
)

// Admission explains policy, a selected ICE pair explains transport, and
// ContentPathSelected alone describes which paths delivered useful data.
func connectionEvidence(record diagnostics.Record, symbols Symbols) (terminalcanvas.Line, bool) {
	fields := record.Payload()
	var message string
	switch record.Name() {
	case "receive_admission_decision":
		if fields.Get("terminal_owner").Text() == "resume_failure" {
			message = "Relay content could not resume."
			break
		}
		switch fields.Get("trigger").Text() {
		case "relay_only_policy":
			message = "Relay-only mode disables direct connections."
		case "auto_policy":
			message = "Automatic mode allows relay data while direct paths connect or transfer in parallel."
		case "peer_failed", "peer_detached":
			if fields.Get("terminal_owner").Text() == "p2p_unavailable" {
				message = "Direct path unavailable. P2P-only mode disallows relay data."
			}
		}
	case "native_connectivity":
		pair := fields.Get("selected_pair")
		if pair.Present() {
			message = formatSelectedPair(pair, record.Correlation().Get("peer_attempt_id").Text())
		}
	}
	if message == "" {
		return terminalcanvas.Line{}, false
	}
	return statusLine(symbols.Path, escapedDisplay(message), terminalcanvas.StyleMuted), true
}

func formatSelectedPair(pair diagnostics.Value, attemptID string) string {
	local, remote := pair.Get("local_type").Text(), pair.Get("remote_type").Text()
	label := "ICE selected"
	if local == "relay" || remote == "relay" {
		label += " TURN relay"
	}
	if attemptID != "" {
		label += " [" + attemptID + "]"
	}
	protocol := strings.ToUpper(pair.Get("protocol").Text())
	if ip, err := netip.ParseAddr(pair.Get("local_address").Text()); err == nil {
		if ip.Unmap().Is4() {
			protocol += " IPv4"
		} else {
			protocol += " IPv6"
		}
	}
	message := label + ": " + protocol + " (" + local + " to " + remote + ")"
	if rtt := pair.Get("pair_rtt_ms").Uint(); rtt > 0 {
		message += ", " + strconv.FormatUint(rtt, 10) + " ms RTT"
	}
	return message
}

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
	// Runtime shutdown and clean post-admission retirement are not warnings;
	// keep -v free of teardown noise during normal lifecycle transitions.
	if disposition == "session_unavailable" || disposition == "admitted" {
		return terminalcanvas.Line{}, false
	}
	prefix := "Peer connection attempt"
	if generation := f.Get("local_generation").Text(); generation != "" && generation != "0" {
		prefix += " #" + generation
	}
	if disposition == "session_unsafe" {
		consequence := f.Get("consequence_provenance").Text()
		message := prefix + ": session aborted."
		if consequence != "" && consequence != "unbound" {
			message = prefix + ": session aborted (" + strings.ReplaceAll(consequence, "_", " ") + ")."
		}
		return statusLine(symbols.Warning, escapedDisplay(message), terminalcanvas.StyleWarning), true
	}
	provenance := f.Get("transition_provenance").Text()
	// Only suppress local-stop teardowns once the transfer itself has begun
	// stopping; non-local failures (timeouts, remote rejections, signaling
	// errors) remain visible even if diagnostic drain raced with shutdown.
	if isReceiverLocalStopProvenance(provenance) {
		if localStop := f.Get("local_stop_reason").Text(); localStop != "" && localStop != "none" {
			return terminalcanvas.Line{}, false
		}
	}
	reason, warning, ok := receiverTerminationReason(f, provenance)
	if !ok {
		return terminalcanvas.Line{}, false
	}
	symbol, style := symbols.Path, terminalcanvas.StyleMuted
	if warning {
		symbol, style = symbols.Warning, terminalcanvas.StyleWarning
	}
	return statusLine(symbol, escapedDisplay(prefix+": "+reason), style), true
}

func isReceiverLocalStopProvenance(provenance string) bool {
	return provenance == "local_explicit_stop" || provenance == "local_context_ended"
}

func receiverTerminationReason(f diagnostics.Value, provenance string) (string, bool, bool) {
	switch provenance {
	case "runtime_stopping", "local_admitted":
		return "", false, false
	case "local_negotiation_timeout":
		return "negotiation timed out.", true, true
	case "local_admission_timeout":
		return "admission timed out.", true, true
	case "remote_operation_rejected":
		return "rejected by sender.", true, true
	case "remote_operation_retry":
		return "retry requested by sender.", false, true
	case "remote_unknown_control", "remote_control_malformed":
		return "invalid signaling control.", true, true
	case "local_operation_contract", "signaling_adapter_contract":
		return "signaling failed.", true, true
	case "local_negotiation_failure":
		if reason, ok := receiverFailureDetail(f); ok {
			return reason, true, true
		}
		return "negotiation failed.", true, true
	case "", "unbound", "local_explicit_stop", "local_context_ended":
		if reason, ok := receiverFailureDetail(f); ok {
			return reason, true, true
		}
		return "", false, false
	default:
		if reason, ok := receiverFailureDetail(f); ok {
			return reason, true, true
		}
		return strings.ReplaceAll(provenance, "_", " ") + ".", true, true
	}
}

func receiverFailureDetail(f diagnostics.Value) (string, bool) {
	if reason, ok := receiverCauseClassReason(f.Get("retained_cause_classes")); ok {
		return reason, true
	}
	if f.Get("peer_shutdown_failed").Bool() {
		return "peer shutdown failed.", true
	}
	if f.Get("channel_drain_failed").Bool() {
		return "channel drain failed.", true
	}
	return "", false
}

func receiverCauseClassReason(classes diagnostics.Value) (string, bool) {
	hasUnknown := false
	firstUnmapped := ""
	for _, element := range classes.Elements() {
		class := element.Text()
		switch class {
		case "", "runtime_closed":
			continue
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
		case "peer_shutdown":
			return "peer shutdown failed.", true
		case "channel_drain":
			return "channel drain failed.", true
		case "unknown":
			hasUnknown = true
		default:
			if firstUnmapped == "" {
				firstUnmapped = class
			}
		}
	}
	if firstUnmapped != "" {
		return strings.ReplaceAll(firstUnmapped, "_", " ") + ".", true
	}
	if hasUnknown {
		return "failed.", true
	}
	return "", false
}
