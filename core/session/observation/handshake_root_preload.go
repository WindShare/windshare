package sessionobs

import (
	"strconv"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const handshakeRootPreloadEventName = "handshake_root_preload"

// HandshakeRootPreloadOutcome summarizes the handshake-level root preload
// disposition without exposing filenames, paths, or plaintext catalog data.
type HandshakeRootPreloadOutcome uint8

const (
	HandshakeRootPreloadSent HandshakeRootPreloadOutcome = iota + 1
	HandshakeRootPreloadAdmitted
	HandshakeRootPreloadOmitted
	HandshakeRootPreloadRejected
)

func (value HandshakeRootPreloadOutcome) DiagnosticName() string {
	switch value {
	case HandshakeRootPreloadSent:
		return "sent"
	case HandshakeRootPreloadAdmitted:
		return "admitted"
	case HandshakeRootPreloadOmitted:
		return "omitted"
	case HandshakeRootPreloadRejected:
		return "rejected"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}

// HandshakeRootPreloadOmissionReason is the diagnostic vocabulary for the
// handshake_root_preload omission_reason trace field across sender and receiver
// roles. Wire ServerHello intentionally carries only a zero length; sender
// local traces record the concrete preparation cause (multi_page / exceeds_limit
// / unavailable) while receiver traces record sender_omitted or not_requested.
// Sender preparation configuration models its closed subset separately so
// non-preparation values remain unrepresentable there.
type HandshakeRootPreloadOmissionReason uint8

const (
	HandshakeRootPreloadOmissionNone HandshakeRootPreloadOmissionReason = iota
	// Protocol request flag: ClientHello did not request root preload.
	HandshakeRootPreloadOmissionNotRequested
	// Receiver observation: ClientHello requested preload, wire ServerHello carried zero length.
	HandshakeRootPreloadOmissionSenderOmitted
	// Sender preparation outcomes emitted only in local sender traces.
	HandshakeRootPreloadOmissionMultiPage
	HandshakeRootPreloadOmissionExceedsLimit
	HandshakeRootPreloadOmissionUnavailable
)

func (value HandshakeRootPreloadOmissionReason) DiagnosticName() string {
	switch value {
	case HandshakeRootPreloadOmissionNone:
		return "none"
	case HandshakeRootPreloadOmissionNotRequested:
		return "not_requested"
	case HandshakeRootPreloadOmissionSenderOmitted:
		return "sender_omitted"
	case HandshakeRootPreloadOmissionMultiPage:
		return "multi_page"
	case HandshakeRootPreloadOmissionExceedsLimit:
		return "exceeds_limit"
	case HandshakeRootPreloadOmissionUnavailable:
		return "unavailable"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}

// HandshakeRootPreloadFailureReason classifies fail-closed receiver rejections
// tied to the handshake root preload boundary.
type HandshakeRootPreloadFailureReason uint8

const (
	HandshakeRootPreloadFailureNone HandshakeRootPreloadFailureReason = iota
	HandshakeRootPreloadFailureUnsolicited
	HandshakeRootPreloadFailureInvalidLength
	HandshakeRootPreloadFailureAuth
	HandshakeRootPreloadFailureCatalog
	HandshakeRootPreloadFailureBudget
	HandshakeRootPreloadFailureCanceled
)

func (value HandshakeRootPreloadFailureReason) DiagnosticName() string {
	switch value {
	case HandshakeRootPreloadFailureNone:
		return "none"
	case HandshakeRootPreloadFailureUnsolicited:
		return "unsolicited"
	case HandshakeRootPreloadFailureInvalidLength:
		return "invalid_length"
	case HandshakeRootPreloadFailureAuth:
		return "auth_failed"
	case HandshakeRootPreloadFailureCatalog:
		return "catalog_invalid"
	case HandshakeRootPreloadFailureBudget:
		return "budget_exceeded"
	case HandshakeRootPreloadFailureCanceled:
		return "canceled"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}

// HandshakeRootPreloadObserved records one handshake's root-preload decision
// and admission outcome. Unlike operation observations, handshakes precede
// OperationID and MessageKind and may fail before ProtocolSessionID exists.
type HandshakeRootPreloadObserved struct {
	ObservedAtTime  time.Time
	Role            protocolsession.Role
	ProtocolSession protocolsession.ProtocolSessionID
	Lane            session.LaneIdentity
	Requested       bool
	Outcome         HandshakeRootPreloadOutcome
	OmissionReason  HandshakeRootPreloadOmissionReason
	FailureReason   HandshakeRootPreloadFailureReason
	CiphertextBytes uint32
	HandshakeRTT    time.Duration
	HasHandshakeRTT bool
}

func (value HandshakeRootPreloadObserved) ObservedAt() time.Time { return value.ObservedAtTime }

func (HandshakeRootPreloadObserved) protocolObservation() {}

func (value HandshakeRootPreloadObserved) DiagnosticRecord() diagnostics.Record {
	fields := diagnostics.Fields{
		"role":      diagnostics.Text(value.Role.DiagnosticName()),
		"requested": diagnostics.Bool(value.Requested),
		"outcome":   diagnostics.Text(value.Outcome.DiagnosticName()),
	}
	if !value.ObservedAtTime.IsZero() {
		fields["observed_at"] = diagnostics.Text(value.ObservedAtTime.UTC().Format(time.RFC3339Nano))
	}
	if value.Outcome == HandshakeRootPreloadOmitted && value.OmissionReason != HandshakeRootPreloadOmissionNone {
		fields["omission_reason"] = diagnostics.Text(value.OmissionReason.DiagnosticName())
	}
	if value.Outcome == HandshakeRootPreloadRejected && value.FailureReason != HandshakeRootPreloadFailureNone {
		fields["failure_reason"] = diagnostics.Text(value.FailureReason.DiagnosticName())
	}
	if value.CiphertextBytes > 0 {
		fields["ciphertext_bytes"] = diagnostics.Uint(uint64(value.CiphertextBytes))
	}
	if value.HasHandshakeRTT {
		rtt := max(value.HandshakeRTT, 0)
		fields["handshake_rtt_ms"] = diagnostics.Millis(rtt)
	}
	record := diagnostics.New(handshakeRootPreloadEventName, fields)
	if !value.ObservedAtTime.IsZero() {
		record = record.At(value.ObservedAtTime)
	}
	corr := diagnostics.Fields{}
	if !value.ProtocolSession.IsZero() {
		corr["protocol_session_id"] = diagnostics.Identity(value.ProtocolSession[:])
	}
	if value.Lane.ID != 0 {
		corr["lane_id"] = diagnostics.Number(float64(value.Lane.ID))
		corr["lane_epoch"] = diagnostics.Number(float64(value.Lane.Epoch))
	}
	if len(corr) > 0 {
		record = record.Correlate(corr)
	}
	return record
}
