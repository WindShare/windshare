package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/diaglog"
)

func TestShareReadyEventsPreserveHumanMilestoneOrder(t *testing.T) {
	var stderr bytes.Buffer
	trace := newFakeUserTrace(diaglog.RunStatus{})
	app := &App{
		Stderr: &stderr,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{Interactive: true}
		}),
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return trace, nil
		},
	}
	runtime, err := app.newCommandRuntime(commandShare, testExactTraceOptions("share.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.PublishShareReady(liveshare.SelectedRootSummary{}, engine.RelayOrigin{Scheme: "wss", Host: "relay.example", Port: 443})
	runtime.Close()

	records := trace.recorded()
	want := []string{"ready", "sharing_subject_selected", "relay_connected"}
	if len(records) != len(want) {
		t.Fatalf("records = %#v", records)
	}
	for i := range want {
		if records[i].Event != want[i] {
			t.Fatalf("event[%d] = %q, want %q", i, records[i].Event, want[i])
		}
	}
	out := stderr.String()
	readyIdx := strings.Index(out, "WindShare is ready")
	sharingIdx := strings.Index(out, "Sharing:")
	relayIdx := strings.Index(out, "Relay: Connected")
	if readyIdx < 0 || sharingIdx <= readyIdx || relayIdx <= sharingIdx {
		t.Fatalf("human ready order = %q", out)
	}
}

func TestRelayAuthorizationTraceLevelsAndStartupFlushOrdering(t *testing.T) {
	var stderr bytes.Buffer
	trace := newFakeUserTrace(diaglog.RunStatus{})
	app := &App{
		Stderr: &stderr,
		terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
			return terminalcanvas.Capabilities{Interactive: true}
		}),
		openUserTrace: func(diaglog.Target, string, diaglog.RunOptions) (runTraceRecorder, error) {
			return trace, nil
		},
	}
	runtime, err := app.newCommandRuntime(commandShare, testExactTraceOptions("share.ndjson"))
	if err != nil {
		t.Fatal(err)
	}

	observations := make(chan engine.Observation, 8)
	flush, done := startShareObservationLoop(observations, runtime)

	eu := engine.RelayOrigin{Scheme: "wss", Host: "eu1.example", Port: 443}
	cn := engine.RelayOrigin{Scheme: "wss", Host: "cn1.example", Port: 443}
	deniedFailure := engine.Failure{Code: engine.FailureRelayAccessDenied}
	observations <- engine.Observation{Event: engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true, Failure: &deniedFailure}}
	observations <- engine.Observation{Event: engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionDenied, Terminal: true, Failure: &deniedFailure}}
	observations <- engine.Observation{Event: engine.RelayRecovery{Origin: eu, Attempt: 1, State: engine.RelayRecoverySucceeded, Generation: 1}}
	observations <- engine.Observation{Event: engine.RelayAvailability{Available: 1, Total: 1, EverReady: true}}

	flush()
	runtime.PublishShareReady(liveshare.SelectedRootSummary{}, eu)
	close(observations)
	<-done
	runtime.Close()

	out := stderr.String()
	connectedIdx := strings.Index(out, "Relay connected: eu1.example:443.")
	availIdx := strings.Index(out, "1 of 1 relays.")
	readyIdx := strings.Index(out, "WindShare is ready")
	if connectedIdx < 0 || availIdx < 0 || readyIdx < 0 || connectedIdx >= readyIdx || availIdx >= readyIdx {
		t.Fatalf("startup observations interleaved after ready banner: %q", out)
	}

	var authLevels []string
	for _, record := range trace.recorded() {
		if record.Event == "relay_authorization" {
			authLevels = append(authLevels, record.Level)
		}
	}
	if len(authLevels) != 2 || authLevels[0] != "info" || authLevels[1] != "warn" {
		t.Fatalf("relay_authorization trace levels = %v, want [info warn]", authLevels)
	}
}
