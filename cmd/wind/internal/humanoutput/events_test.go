package humanoutput

import (
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestSharingSubjectUsesOnlySelectedRootFacts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		subject SharingSubject
		want    string
	}{
		{"file", SharingSubject{Kind: SharingFile, Name: "photo.jpg", FileBytes: 8_200_000}, "Sharing: photo.jpg (file, 7.8 MB)"},
		{"directory", SharingSubject{Kind: SharingDirectory, Name: "photos"}, "Sharing: photos/ (directory)"},
		{"multiple", SharingSubject{Kind: SharingMultiple, SelectedItems: 3}, "Sharing: 3 selected items"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := lineText(formatSharingSubject(test.subject, SelectSymbols(false))); !strings.Contains(got, test.want) {
				t.Fatalf("subject line = %q, want substring %q", got, test.want)
			}
		})
	}
}

func TestDiscoveryMilestoneRespectsCounterExactness(t *testing.T) {
	t.Parallel()
	exact := lineText(formatDiscoveryMilestone(transfer.ReceiveProgressSnapshot{
		Discovery:       transfer.DiscoveryComplete,
		DiscoveredFiles: 2,
		DiscoveredBytes: 1_500_000_000,
		CountersExact:   true,
	}, SelectSymbols(false)))
	if !strings.Contains(exact, "Discovery complete: 2 files | 1.40 GB") {
		t.Fatalf("exact discovery milestone = %q", exact)
	}

	inexact := lineText(formatDiscoveryMilestone(transfer.ReceiveProgressSnapshot{
		Discovery:       transfer.DiscoveryComplete,
		DiscoveredFiles: 2,
		DiscoveredBytes: 1_500_000_000,
		CountersExact:   false,
	}, SelectSymbols(false)))
	if !strings.Contains(inexact, "Discovery complete: >=2 files | >=1.39 GB") {
		t.Fatalf("inexact discovery milestone = %q", inexact)
	}
}

func TestFallbackUsesUserFacingPathNames(t *testing.T) {
	t.Parallel()
	event := engine.Fallback{
		From:    engine.TransportWebRTC,
		To:      engine.TransportRelay,
		Failure: engine.Failure{Code: engine.FailureDirectUnavailable},
	}
	if got := lineText(formatFallback(event, SelectSymbols(false))); !strings.Contains(got, "WebRTC path unavailable; using Relay") {
		t.Fatalf("fallback line = %q", got)
	}
}

func TestFailedRelayRecoveryRemainsAWarningWhenRedirected(t *testing.T) {
	origin := engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443}
	failure := engine.Failure{Code: engine.FailureRelayUnavailable}
	event := engine.RelayRecovery{
		Origin:  origin,
		Attempt: 2,
		State:   engine.RelayRecoveryFailed,
		Failure: &failure,
	}
	harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	harness.renderer.RenderRelayRecovery(event, false)
	if output := harness.buffer.String(); !strings.Contains(output, "Relay recovery attempt 2 failed") {
		t.Fatalf("redirected recovery warning = %q", output)
	}
}

func TestRelayRecoverySeparatesNonTerminalReasonsFromTerminalAdvice(t *testing.T) {
	t.Parallel()
	origin := engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443}
	for _, tc := range []struct {
		name      string
		failure   engine.Failure
		want      string
		forbidden []string
	}{
		{
			name:      "not found omits link retry advice during auto recovery",
			failure:   engine.Failure{Code: engine.FailureRelayNotFound},
			want:      "The share is not currently available.",
			forbidden: []string{"Retry the original link", "Retry after"},
		},
		{
			name:      "share not ready omits polling retry after during auto recovery",
			failure:   engine.Failure{Code: engine.FailureShareNotReady, RetryAfter: 250 * time.Millisecond},
			want:      "The share is not ready yet.",
			forbidden: []string{"Retry after"},
		},
		{
			name:      "relay unavailable omits server cooldown during auto recovery",
			failure:   engine.Failure{Code: engine.FailureRelayUnavailable, RetryAfter: 30 * time.Second},
			want:      "The relay is unavailable.",
			forbidden: []string{"Retry after"},
		},
		{
			name:      "network unavailable omits manual retry advice during auto recovery",
			failure:   engine.Failure{Code: engine.FailureNetworkUnavailable},
			want:      "The WindShare network is unavailable.",
			forbidden: []string{"Check your connection and retry"},
		},
	} {
		failure := tc.failure
		line := lineText(formatRelayRecovery(engine.RelayRecovery{
			Origin:  origin,
			Attempt: 2,
			State:   engine.RelayRecoveryFailed,
			Failure: &failure,
		}, SelectSymbols(false)))
		if !strings.Contains(line, tc.want) {
			t.Errorf("%s: recovery line = %q, want substring %q", tc.name, line, tc.want)
		}
		for _, bad := range tc.forbidden {
			if strings.Contains(line, bad) {
				t.Errorf("%s: non-terminal recovery line leaked %q: %q", tc.name, bad, line)
			}
		}
	}

	denied := engine.Failure{Code: engine.FailureRelayAccessDenied}
	terminal := lineText(formatRelayRecovery(engine.RelayRecovery{
		Origin:   origin,
		Attempt:  1,
		State:    engine.RelayRecoveryFailed,
		Terminal: true,
		Failure:  &denied,
	}, SelectSymbols(false)))
	if !strings.Contains(terminal, "Check your account or relay authorization.") {
		t.Fatalf("terminal recovery line omitted actionable advice: %q", terminal)
	}

	terminalWithBandwidth := lineText(formatRelayRecovery(engine.RelayRecovery{
		Origin:     origin,
		Attempt:    1,
		State:      engine.RelayRecoveryFailed,
		Terminal:   true,
		WaitReason: engine.RelayWaitBandwidth,
		Failure:    &denied,
	}, SelectSymbols(false)))
	if strings.Contains(terminalWithBandwidth, "resume automatically") ||
		!strings.Contains(terminalWithBandwidth, "Relay recovery needs attention") {
		t.Fatalf("terminal recovery line must not claim automatic bandwidth resume: %q", terminalWithBandwidth)
	}

	succeededWithBandwidth := lineText(formatRelayRecovery(engine.RelayRecovery{
		Origin:     origin,
		Attempt:    2,
		Generation: 2,
		State:      engine.RelayRecoverySucceeded,
		WaitReason: engine.RelayWaitBandwidth,
	}, SelectSymbols(false)))
	if strings.Contains(succeededWithBandwidth, "resume automatically") ||
		!strings.Contains(succeededWithBandwidth, "Relay connection restored") {
		t.Fatalf("succeeded recovery line must not render bandwidth wait: %q", succeededWithBandwidth)
	}

	harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	harness.renderer.RenderWarning(engine.Failure{Code: engine.FailureRelayNotFound, RetryAfter: 5 * time.Second})
	warning := harness.buffer.String()
	if !strings.Contains(warning, "Warning: The share is not currently available.") ||
		strings.Contains(warning, "Retry the original link") || strings.Contains(warning, "Retry after") {
		t.Fatalf("non-terminal warning leaked retry advice: %q", warning)
	}
}

func TestPeerAttemptIdentitySurvivesEventSequenceAndInterleaving(t *testing.T) {
	harness := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
	for _, id := range []string{"first", "second", "first", "first"} {
		record := diagnostics.New("peer_attempt", diagnostics.Fields{"stage": diagnostics.Text("started")}).
			Correlate(diagnostics.Fields{"peer_attempt_id": diagnostics.Text(id)})
		harness.renderer.RenderDiagnostic(record)
	}
	output := harness.buffer.String()
	if strings.Count(output, "Connection [first]:") != 3 || strings.Count(output, "Connection [second]:") != 1 {
		t.Fatalf("lost attempt ownership: %s", output)
	}
}

func TestPeerAdmissionReportsRejectionAndDeliveryWithoutClaimingConnection(t *testing.T) {
	tests := []struct {
		disposition, delivery, stage, want string
		warning                            bool
	}{
		{"rejected", "delivered", "admission-response-settled", "admission rejected (admission limited). Retry after 1000 ms.", true},
		{"rejected", "failed", "admission-response-settled", "Admission response delivery failed.", true},
		{"accepted", "failed", "admission-response-settled", "Admission response delivery failed.", true},
		{"accepted", "delivered", "admission-response-settled", "admission accepted.", false},
		{"accepted", "delivered", "admitted", "connected.", false},
	}
	for _, test := range tests {
		record := diagnostics.New("peer_attempt", diagnostics.Fields{"stage": diagnostics.Text(test.stage),
			"admission": diagnostics.Object(diagnostics.Fields{"disposition": diagnostics.Text(test.disposition), "response_delivery": diagnostics.Text(test.delivery)}),
			"rejection": diagnostics.Object(diagnostics.Fields{"code": diagnostics.Text("admission-limited"), "retry_after_ms": diagnostics.Uint(1000)})})
		line := formatPeerAttempt(record, SelectSymbols(false))
		text := lineText(line)
		if !strings.Contains(text, test.want) || test.stage != "admitted" && strings.Contains(text, "connected.") {
			t.Errorf("misleading admission: %s", text)
		}
		if test.warning && line.Spans()[0].Style != terminalcanvas.StyleWarning {
			t.Errorf("missing warning: %s", text)
		}
	}
}

func TestPeerAttemptNamesOnlyAnAdmittedRoute(t *testing.T) {
	for _, test := range []struct{ route, want string }{{"", "Connection ["}, {"direct", "Direct connection ["}, {"turn", "TURN relay connection ["}} {
		record := diagnostics.New("peer_attempt", diagnostics.Fields{"stage": diagnostics.Text("admitted"), "route": diagnostics.Text(test.route)})
		line := lineText(formatPeerAttempt(record, SelectSymbols(false)))
		if !strings.Contains(line, test.want) {
			t.Errorf("route=%s: %s", test.route, line)
		}
	}
}

func TestUnknownDiagnosticsRemainQuietAndProviderTextCannotControlTerminal(t *testing.T) {
	harness := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
	harness.renderer.RenderDiagnostic(diagnostics.New("new.event", nil))
	if harness.buffer.Len() != 0 {
		t.Fatal("unknown diagnostics reached ordinary display")
	}
	record := diagnostics.New("peer_attempt", diagnostics.Fields{"failure": diagnostics.Object(diagnostics.Fields{"message": diagnostics.Text("bad\x1b[2J\r\nline")})})
	harness.renderer.RenderDiagnostic(record)
	if strings.Contains(harness.buffer.String(), "\x1b[2J") || strings.Contains(harness.buffer.String(), "\r") {
		t.Fatal("provider text controlled terminal")
	}
}

func TestVerboseReceiverTerminationRendersOnlyActionablePeerFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		fields diagnostics.Fields
		want   string
	}{
		{
			name: "negotiation timeout renders in verbose",
			fields: diagnostics.Fields{
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("local_negotiation_timeout"),
				"local_stop_reason":     diagnostics.Text("none"),
			},
			want: "Peer connection attempt: negotiation timed out.",
		},
		{
			name: "admission timeout renders in verbose",
			fields: diagnostics.Fields{
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("local_admission_timeout"),
				"local_stop_reason":     diagnostics.Text("none"),
			},
			want: "Peer connection attempt: admission timed out.",
		},
		{
			name: "remote rejection renders in verbose",
			fields: diagnostics.Fields{
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("remote_operation_rejected"),
				"local_stop_reason":     diagnostics.Text("none"),
			},
			want: "Peer connection attempt: rejected by sender.",
		},
		{
			name: "channel admission cause under local explicit stop renders specific cause over unknown",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("unknown"), diagnostics.Text("channel_admission")),
			},
			want: "Peer connection attempt: channel admission failed.",
		},
		{
			name: "unknown ICE failure under active transfer renders generic failure",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("unknown")),
			},
			want: "Peer connection attempt: failed.",
		},
		{
			name: "session unsafe renders consequence provenance",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("session_unsafe"),
				"consequence_provenance": diagnostics.Text("remote_session_rejected"),
				"local_stop_reason":      diagnostics.Text("runtime_session_failure"),
			},
			want: "Peer connection attempt: session aborted (remote session rejected).",
		},
		{
			name: "session unavailable stays quiet even with teardown failures",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("session_unavailable"),
				"transition_provenance":  diagnostics.Text("runtime_stopping"),
				"local_stop_reason":      diagnostics.Text("none"),
				"peer_shutdown_failed":   diagnostics.Bool(true),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("runtime_closed"), diagnostics.Text("peer_shutdown")),
			},
		},
		{
			name: "normal completion teardown stays quiet",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("normal_completion"),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("channel_admission")),
			},
		},
		{
			name: "clean prewarm or exploration retirement without failure causes stays quiet",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(),
			},
		},
		{
			name: "admitted signaling retirement stays quiet",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("admitted"),
				"transition_provenance":  diagnostics.Text("local_admitted"),
				"consequence_provenance": diagnostics.Text("local_admitted"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(),
			},
		},
		{
			name: "non-local failure stays visible even if local_stop_reason raced with drain",
			fields: diagnostics.Fields{
				"local_generation":      diagnostics.Uint(2),
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("remote_operation_rejected"),
				"local_stop_reason":     diagnostics.Text("output_admission"),
			},
			want: "! Peer connection attempt #2: rejected by sender.",
		},
		{
			name: "remote retry renders without warning symbol",
			fields: diagnostics.Fields{
				"local_generation":      diagnostics.Uint(3),
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("remote_operation_retry"),
				"local_stop_reason":     diagnostics.Text("none"),
			},
			want: "> Peer connection attempt #3: retry requested by sender.",
		},
		{
			name: "peer shutdown failure under fallback_allowed renders specific reason over unknown",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("unknown"), diagnostics.Text("peer_shutdown")),
			},
			want: "! Peer connection attempt: peer shutdown failed.",
		},
		{
			name: "channel drain flag without class under fallback_allowed still renders",
			fields: diagnostics.Fields{
				"disposition":           diagnostics.Text("fallback_allowed"),
				"transition_provenance": diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":     diagnostics.Text("none"),
				"channel_drain_failed":  diagnostics.Bool(true),
			},
			want: "! Peer connection attempt: channel drain failed.",
		},
		{
			name: "future unmapped cause class falls back to readable text instead of disappearing",
			fields: diagnostics.Fields{
				"disposition":            diagnostics.Text("fallback_allowed"),
				"transition_provenance":  diagnostics.Text("local_explicit_stop"),
				"local_stop_reason":      diagnostics.Text("none"),
				"retained_cause_classes": diagnostics.Array(diagnostics.Text("ice_failed")),
			},
			want: "! Peer connection attempt: ice failed.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := diagnostics.New("receiver_termination", tc.fields)
			verbose := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
			verbose.renderer.RenderDiagnostic(record)
			got := verbose.buffer.String()
			if tc.want == "" {
				if got != "" {
					t.Fatalf("verbose output = %q, want empty", got)
				}
			} else if !strings.Contains(got, tc.want) {
				t.Fatalf("verbose output = %q, want substring %q", got, tc.want)
			}

			quiet := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
			quiet.renderer.RenderDiagnostic(record)
			if quiet.buffer.Len() != 0 {
				t.Fatalf("non-verbose mode rendered receiver_termination: %q", quiet.buffer.String())
			}
		})
	}
}

func TestAuthorizationStatesAreExhaustivelyFormattedWithoutAttemptCounters(t *testing.T) {
	t.Parallel()
	origin := engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443}
	for _, state := range serviceauthority.AllAdmissionStates() {
		if state == serviceauthority.AdmissionReady {
			continue
		}
		t.Run(state.Name(), func(t *testing.T) {
			terminal := state == serviceauthority.AdmissionDenied || state == serviceauthority.AdmissionAnonymousDisallowed
			line, ok := formatRelayAuthorization(engine.RelayAuthorization{
				Origin:   origin,
				Attempt:  1,
				State:    state,
				Terminal: terminal,
			}, SelectSymbols(false))
			if !ok {
				t.Fatalf("formatRelayAuthorization(%s) returned ok=false", state.Name())
			}
			got := lineText(line)
			if strings.Contains(got, "Relay recovery attempt") {
				t.Fatalf("%s rendered as a bare attempt counter: %q", state.Name(), got)
			}
			switch state {
			case serviceauthority.AdmissionPendingAttribution:
				if !strings.Contains(got, "relay.example:443") {
					t.Fatalf("pending_attribution = %q, want relay host:port", got)
				}
				// Signing in does not interrupt an in-flight anonymous reservation, and no dial retry happened yet.
				for _, bad := range []string{"account", "attribution", "log in", "sign in", "retrying"} {
					if strings.Contains(strings.ToLower(got), bad) {
						t.Fatalf("pending_attribution = %q, must not contain %q", got, bad)
					}
				}
			case serviceauthority.AdmissionAnonymousDisallowed:
				if !strings.Contains(got, "relay.example:443") || !strings.Contains(strings.ToLower(got), "skipping") {
					t.Fatalf("anonymous_disallowed = %q, want relay host:port and skip reason", got)
				}
			case serviceauthority.AdmissionDenied:
				if !strings.Contains(strings.ToLower(got), "denied") || strings.Contains(got, "relay.example:443") {
					t.Fatalf("denied = %q, want relay-agnostic official denial message", got)
				}
			}

			// Invalid/zero origin must never render ":0".
			zeroLine, zeroOK := formatRelayAuthorization(engine.RelayAuthorization{
				Attempt:  1,
				State:    state,
				Terminal: terminal,
			}, SelectSymbols(false))
			if !zeroOK || strings.Contains(lineText(zeroLine), ":0") {
				t.Fatalf("zero-origin %s = (%q, %v)", state.Name(), lineText(zeroLine), zeroOK)
			}
		})
	}
}

func TestRendererAuthorizationVisibilityAndDeduplication(t *testing.T) {
	t.Parallel()
	eu := engine.RelayOrigin{Scheme: "wss", Host: "eu1.example", Port: 443}
	cn := engine.RelayOrigin{Scheme: "wss", Host: "cn1.example", Port: 443}

	t.Run("default mode suppresses internal coordination and deduplicates shared waits", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderRelayAvailability(engine.RelayAvailability{Available: 0, Total: 2, EverReady: false})
		harness.renderer.RenderRelayAvailability(engine.RelayAvailability{Available: 0, Total: 1, EverReady: false})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 1, State: serviceauthority.AdmissionPendingSetup})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionPendingSetup})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionPendingAttribution})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true})
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		// Slower startup sibling (Generation == 0) after eu connected stays deduplicated.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, Generation: 0, State: serviceauthority.AdmissionPendingSetup})
		// Connected relay recovery (Generation > 0) renders once for the new recovery episode.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionPendingSetup})

		out := harness.buffer.String()
		if got := strings.Count(out, "Waiting for a relay before publishing the link"); got != 1 {
			t.Fatalf("waiting-for-relay count = %d, want 1; output=%q", got, out)
		}
		if got := strings.Count(out, "Setting up official-service access"); got != 2 {
			t.Fatalf("setup line count = %d, want 2 (1 deduplicated startup + 1 post-connect recovery); output=%q", got, out)
		}
		if strings.Contains(out, "cn1.example:443") {
			t.Fatalf("default output leaked internal cn1 coordination: %q", out)
		}
	})

	t.Run("default mode deduplicates shared recovery wait across two connected relays", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: cn, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})

		out := harness.buffer.String()
		if got := strings.Count(out, "Refreshing account access"); got != 1 {
			t.Fatalf("expired refresh line count = %d, want 1 across two connected relays; output=%q", got, out)
		}
	})

	t.Run("default mode reports staggered recovery waits for relays that stayed connected", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: cn, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		// eu drops, waits on account refresh, and recovers while cn stays connected.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 2, State: engine.RelayRecoverySucceeded, Generation: 2}, true)
		// Later, cn disconnects for the first time and hits the same shared state; it must not be swallowed.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})

		out := harness.buffer.String()
		if got := strings.Count(out, "Refreshing account access"); got != 2 {
			t.Fatalf("staggered recovery refresh line count = %d, want 2; output=%q", got, out)
		}
	})

	t.Run("unconnected startup sibling changing shared state does not clobber connected recovery wait", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 1, Generation: 0, State: serviceauthority.AdmissionPendingSetup})
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		// Unconnected cn emits a different shared state during startup.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, Generation: 0, State: serviceauthority.AdmissionTemporaryFailure})
		// Connected eu later drops and hits that same shared state; its recovery wait must still render.
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionTemporaryFailure})

		out := harness.buffer.String()
		if got := strings.Count(out, "Account service unavailable"); got != 2 {
			t.Fatalf("temporary failure count = %d, want 2; output=%q", got, out)
		}
	})

	t.Run("default mode deduplicates shared denied state across startup and connected relays in either order", func(t *testing.T) {
		deniedFailure := engine.Failure{Code: engine.FailureRelayAccessDenied}
		for _, startupFirst := range []bool{true, false} {
			harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
			harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
			if startupFirst {
				harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, Generation: 0, State: serviceauthority.AdmissionDenied, Terminal: true, Failure: &deniedFailure})
				harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionDenied, Terminal: true, Failure: &deniedFailure})
			} else {
				harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionDenied, Terminal: true, Failure: &deniedFailure})
				harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, Generation: 0, State: serviceauthority.AdmissionDenied, Terminal: true, Failure: &deniedFailure})
			}

			out := harness.buffer.String()
			if got := strings.Count(out, "Official-service access denied."); got != 1 {
				t.Fatalf("startupFirst=%v denied line count = %d, want 1; output=%q", startupFirst, got, out)
			}
		}
	})

	t.Run("initial sibling connect does not reset active recovery wait deduplication", func(t *testing.T) {
		us := engine.RelayOrigin{Scheme: "wss", Host: "us1.example", Port: 443}
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: cn, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})
		// A third relay finishing its initial connection (Generation == 1, Resume == false) must not clear recovery dedup.
		harness.renderer.RenderRelayRecovery(engine.RelayRecovery{Origin: us, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}, true)
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 2, Generation: 1, State: serviceauthority.AdmissionExpired})

		out := harness.buffer.String()
		if got := strings.Count(out, "Refreshing account access"); got != 1 {
			t.Fatalf("expired refresh line count = %d, want 1; output=%q", got, out)
		}
	})

	t.Run("post-publication anonymous_disallowed renders as visible warning", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
		anonFailure := engine.Failure{Code: engine.FailureRelayAnonymousDisallowed}
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{
			Origin:     eu,
			Attempt:    2,
			Generation: 1,
			State:      serviceauthority.AdmissionAnonymousDisallowed,
			Terminal:   true,
			Failure:    &anonFailure,
		})
		out := harness.buffer.String()
		if !strings.Contains(out, "Relay recovery needs attention: eu1.example:443.") ||
			!strings.Contains(out, "Anonymous shares are not available") ||
			strings.Contains(out, "Skipping") {
			t.Fatalf("post-publication anonymous_disallowed output = %q, want warning without Skipping", out)
		}
	})

	t.Run("verbose mode distinguishes cached skip from post-dial refusal", func(t *testing.T) {
		harness := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: eu, Attempt: 1, State: serviceauthority.AdmissionPendingSetup})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionPendingSetup})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionPendingAttribution})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true})
		harness.renderer.RenderRelayAuthorization(engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true, AfterDial: true})

		out := harness.buffer.String()
		if got := strings.Count(out, "Setting up official-service access"); got != 2 {
			t.Fatalf("verbose setup count = %d, want 2; output=%q", got, out)
		}
		if !strings.Contains(out, "Waiting to join cn1.example:443") ||
			!strings.Contains(out, "Skipping cn1.example:443: does not allow anonymous shares.") ||
			!strings.Contains(out, "cn1.example:443 refused anonymous share; excluding it.") {
			t.Fatalf("verbose output omitted expected cn1 lines: %q", out)
		}
	})
}

func TestReceiverPreSessionTerminalRelayWarningStaysQuietInDefaultMode(t *testing.T) {
	t.Parallel()
	origin := engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443}
	sessionFailed := engine.Failure{Code: engine.FailureSessionFailed}
	preSession := engine.RelayRecovery{
		Origin:   origin,
		Attempt:  1,
		State:    engine.RelayRecoveryFailed,
		Terminal: true,
		Failure:  &sessionFailed,
	}

	quietReceiver := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	quietReceiver.renderer.RenderRelayRecovery(preSession, false)
	if out := quietReceiver.buffer.String(); out != "" {
		t.Fatalf("default receiver pre-session terminal warning = %q, want empty", out)
	}

	verboseReceiver := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
	verboseReceiver.renderer.RenderRelayRecovery(preSession, false)
	if out := verboseReceiver.buffer.String(); !strings.Contains(out, "Relay recovery needs attention: relay.example:443.") {
		t.Fatalf("verbose receiver pre-session terminal warning = %q, want attention line", out)
	}

	postConnect := preSession
	postConnect.Generation = 1
	postConnectHarness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	postConnectHarness.renderer.RenderRelayRecovery(postConnect, false)
	if out := postConnectHarness.buffer.String(); !strings.Contains(out, "Relay recovery needs attention: relay.example:443.") {
		t.Fatalf("post-connect receiver terminal warning = %q, want attention line", out)
	}

	activeSession := preSession
	activeSession.ProtocolSessionID = [16]byte{1}
	activeSessionHarness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	activeSessionHarness.renderer.RenderRelayRecovery(activeSession, false)
	if out := activeSessionHarness.buffer.String(); !strings.Contains(out, "Relay recovery needs attention: relay.example:443.") {
		t.Fatalf("active-session receiver terminal warning = %q, want attention line", out)
	}

	senderHarness := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	senderHarness.renderer.RenderRelayRecovery(preSession, true)
	if out := senderHarness.buffer.String(); !strings.Contains(out, "Relay recovery needs attention: relay.example:443.") {
		t.Fatalf("sender startup terminal warning = %q, want attention line", out)
	}
}

func TestReceiverSupersededInitialHandshakeRendering(t *testing.T) {
	t.Parallel()
	origin := engine.RelayOrigin{Scheme: "wss", Host: "relay-b.example", Port: 443}
	superseded := engine.RelayRecovery{
		Origin:            origin,
		Attempt:           1,
		State:             engine.RelayRecoverySuperseded,
		ProtocolSessionID: [16]byte{1},
	}

	quiet := newRenderHarness(t, terminalcanvas.Capabilities{}, false)
	quiet.renderer.RenderRelayRecovery(superseded, false)
	if out := quiet.buffer.String(); out != "" {
		t.Fatalf("default mode rendered superseded handshake: %q, want empty", out)
	}

	verbose := newRenderHarness(t, terminalcanvas.Capabilities{}, true)
	verbose.renderer.RenderRelayRecovery(superseded, false)
	out := verbose.buffer.String()
	if !strings.Contains(out, "relay-b.example:443") || !strings.Contains(out, "superseded") {
		t.Fatalf("verbose output = %q, want neutral superseded line with relay host", out)
	}
	if strings.Contains(out, "failed") || strings.Contains(out, "unexpected") || strings.Contains(out, "!") {
		t.Fatalf("verbose output rendered superseded handshake as failure/warning: %q", out)
	}
}
