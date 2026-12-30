package relayset

import (
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/networkendpoint"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

const (
	relayEligibilityEvent = "receive.relay_eligibility"
	stopCached            = "stop_cached"
)

// A probe can become due between waves. Keep the last issued round distinct
// from the round that supplied the receipt (a retired lane has no such round).
func (recovery *ReceiverRecovery) eligibilityFieldsLocked(endpoint, transition string) diagnostics.Fields {
	fields := diagnostics.Fields{
		"transition":   diagnostics.Text(transition),
		"latest_round": diagnostics.Uint(recovery.nextWaveID),
	}
	if relay, err := networkendpoint.NormalizeRelay(endpoint); err == nil {
		fields["relay_id"] = diagnostics.Identity(relay.Identity[:])
	}
	return fields
}

func (recovery *ReceiverRecovery) traceStopLocked(endpoint, transition string, reportWave uint64) {
	sink := recovery.options.Diagnostics
	if !sink.Enabled() {
		return
	}
	fields := recovery.eligibilityFieldsLocked(endpoint, transition)
	if reportWave != 0 {
		fields["report_round"] = diagnostics.Uint(reportWave)
	}
	if transition == stopCached {
		fields["probe_after_ms"] = diagnostics.Millis(receiverStopProbeInterval)
	}
	sink.Emit(diagnostics.New(relayEligibilityEvent, fields))
}

func (recovery *ReceiverRecovery) traceProxyFailoverLocked(endpoint string, round uint64) {
	if sink := recovery.options.Diagnostics; sink.Enabled() {
		fields := recovery.eligibilityFieldsLocked(endpoint, "proxy_failover")
		fields["round"] = diagnostics.Uint(round)
		sink.Emit(diagnostics.New(relayEligibilityEvent, fields))
	}
}

func (recovery *ReceiverRecovery) traceCooldownLocked(endpoint string, delay time.Duration, cause error) {
	sink := recovery.options.Diagnostics
	if !sink.Enabled() {
		return
	}
	reason := "server"
	if _, pressure := errors.AsType[*framechannel.BandwidthWaitError](cause); pressure {
		reason = "bandwidth"
	} else if reply, ok := errors.AsType[*relayv2.RelayError](cause); ok && reply != nil && reply.Code == v2.ErrorStarting {
		reason = "share_not_ready"
	}
	fields := recovery.eligibilityFieldsLocked(endpoint, "cooldown")
	fields["delay_ms"] = diagnostics.Millis(delay)
	fields["wait_reason"] = diagnostics.Text(reason)
	sink.Emit(diagnostics.New(relayEligibilityEvent, fields))
}

func (receiver *Receiver) traceDiscoveryResumed(previous, current receiverCandidates) {
	sink := receiver.config.recovery.options.Diagnostics
	if !sink.Enabled() {
		return
	}
	now := receiver.config.Clock.Now()
	trigger := "directory_changed"
	switch {
	case current.pending != nil && previous.pending.NetworkGeneration != current.pending.NetworkGeneration:
		trigger = "network_changed"
	case previous.refreshDue() && current.searchRequested():
		trigger = "search_due"
	case !previous.retryAt.IsZero() && !now.Before(previous.retryAt):
		trigger = "retry_due"
	}
	sink.Emit(diagnostics.New("receive.discovery_resumed", diagnostics.Fields{
		"share_id":           diagnostics.Text(receiver.config.Receiver.Capability.ShareID),
		"round":              diagnostics.Uint(receiver.round()),
		"trigger":            diagnostics.Text(trigger),
		"network_generation": diagnostics.Uint(previous.pending.NetworkGeneration),
		"candidates":         diagnostics.Uint(uint64(len(current.endpoints))),
	}).At(now))
}

// Capture one decision per wave. A connected generation invalidates earlier
// receipts, so neither a stale report nor a late lane failure proves a stop.
func (receiver *Receiver) traceSelection(confirmed bool) {
	recovery := receiver.config.recovery
	sink := recovery.options.Diagnostics
	if !sink.Enabled() {
		return
	}
	candidates := receiver.candidateSnapshot()
	var current, cached, cooling, rechecked, disabled, standby uint64
	recovery.mu.Lock()
	round := receiver.waveID
	now := recovery.options.Clock.Now()
	for _, endpoint := range candidates.endpoints {
		route := recovery.routes[endpoint]
		if route == nil {
			continue
		}
		if route.recheckedIn == round {
			rechecked++
		}
		switch {
		case route.standby():
			standby++
		case route.refusal != nil:
			disabled++
		case route.stop != nil && route.stop.waveID == receiver.waveID:
			current++
		case route.stop != nil:
			cached++
		case route.backoff.until.After(now):
			cooling++
		}
	}
	recovery.mu.Unlock()
	receiver.mu.Lock()
	runtime, failure := receiver.runtime, receiver.failure
	receiver.mu.Unlock()
	fields := diagnostics.Fields{
		"share_id":       diagnostics.Text(receiver.config.Receiver.Capability.ShareID),
		"round":          diagnostics.Uint(round),
		"candidates":     diagnostics.Uint(uint64(len(candidates.endpoints))),
		"complete":       diagnostics.Bool(candidates.pending == nil),
		"connected":      diagnostics.Bool(runtime != nil),
		"stopped":        diagnostics.Uint(current),
		"cached_stops":   diagnostics.Uint(cached),
		"rechecked":      diagnostics.Uint(rechecked),
		"cooling":        diagnostics.Uint(cooling),
		"disabled":       diagnostics.Uint(disabled),
		"standby":        diagnostics.Uint(standby),
		"confirmed_stop": diagnostics.Bool(confirmed),
	}
	if join, ok := errors.AsType[*ReceiverJoinFailure](failure); ok && join != nil {
		fields["retryable"] = diagnostics.Uint(uint64(len(join.retryable)))
		fields["retry_after_ms"] = diagnostics.Millis(join.RetryAfter())
	}
	if candidates.pending != nil {
		switch {
		case !candidates.discoveryPending():
			fields["discovery"] = diagnostics.Text("unavailable")
		case candidates.retryAt.After(now):
			fields["discovery"] = diagnostics.Text("backoff")
			fields["discovery_retry_ms"] = diagnostics.Millis(candidates.retryAt.Sub(now))
		default:
			fields["discovery"] = diagnostics.Text("pending")
		}
	}
	if runtime != nil {
		fields["share_instance_id"] = diagnostics.Identity(runtime.Descriptor().ShareInstance().Bytes())
	}
	sink.Emit(diagnostics.New("receive.relay_selection", fields))
}
