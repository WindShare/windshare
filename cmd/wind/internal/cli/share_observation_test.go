package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/internal/diaglog"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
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
	observations <- engine.Observation{Event: engine.RelayAuthorization{Origin: cn, Attempt: 1, State: serviceauthority.AdmissionAnonymousDisallowed, Terminal: true}}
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

func TestReceiverSupersededRecoveryRecordsInfoTraceWithoutDefaultOutput(t *testing.T) {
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
	runtime, err := app.newCommandRuntime(commandGet, testExactTraceOptions("get.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	relayB := engine.RelayOrigin{Scheme: "wss", Host: "relay-b.example", Port: 443}
	runtime.ObserveEngine(engine.Observation{Event: engine.RelayRecovery{
		Origin:            relayB,
		Attempt:           1,
		State:             engine.RelayRecoverySuperseded,
		ProtocolSessionID: [16]byte{7},
	}})
	runtime.Close()

	if out := stderr.String(); out != "" {
		t.Fatalf("default get stderr = %q, want empty for superseded handshake", out)
	}
	var got []diaglog.RunRecord
	for _, record := range trace.recorded() {
		if record.Event == "relay_recovering" {
			got = append(got, record)
		}
	}
	if len(got) != 1 || got[0].Level != "info" {
		t.Fatalf("relay_recovering records = %+v, want 1 info record", got)
	}
	payload, ok := got[0].Payload.(diagnostics.Value)
	if !ok || payload.Get("state").Text() != "superseded" || payload.Get("failure").Present() {
		t.Fatalf("relay_recovering payload = %+v, want state=superseded without failure", got[0].Payload)
	}
}

func TestStartupAuthorizationDetailSurfacesSanitizedReasonOnlyOnDeniedOfficialAccess(t *testing.T) {
	store := &account.MemoryStore{}
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "abuse\x1b[2Jhold"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		Network: &networkconfig.Config{
			Authority: &account.Config{
				URL:   "https://api.example",
				Root:  [32]byte{1},
				Store: store,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close(t.Context()) }()

	var stderr bytes.Buffer
	app := &App{Stderr: &stderr, application: eng}
	officialAuth := &engine.ShareAuthorization{Kind: engine.ShareOfficialAuthorization}
	selfHostedAuth := &engine.ShareAuthorization{Kind: engine.ShareSelfHostedAuthorization, RelayURL: "https://self.example"}
	deniedFailure := engine.Failure{Code: engine.FailureRelayAccessDenied}

	// Non-official authorizations and non-access-denied failures must yield no detail.
	if got := app.startupAuthorizationDetail(nil, deniedFailure); got != "" {
		t.Fatalf("nil auth detail = %q, want empty", got)
	}
	if got := app.startupAuthorizationDetail(selfHostedAuth, deniedFailure); got != "" {
		t.Fatalf("self-hosted auth detail = %q, want empty", got)
	}
	if got := app.startupAuthorizationDetail(officialAuth, engine.Failure{Code: engine.FailureRelayUnavailable}); got != "" {
		t.Fatalf("non-access-denied detail = %q, want empty", got)
	}

	detail := app.startupAuthorizationDetail(officialAuth, deniedFailure)
	runtime, err := app.newCommandRuntime(commandShare, observationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runtime.StageCommandFailureWithOverride(ExitNetwork, deniedFailure, detail)
	runtime.Close()
	out := stderr.String()
	if !strings.Contains(out, "Error: Official-service access denied:") || !strings.Contains(out, "abuse") || !strings.Contains(out, "hold") {
		t.Fatalf("denied output = %q, want single styled sanitized denial error", out)
	}
	if strings.Contains(out, "\x1b[2J") {
		t.Fatalf("denied output leaked raw terminal control sequence: %q", out)
	}
	if strings.Contains(out, "Relay access was denied.") {
		t.Fatalf("denied output duplicated generic relay-access-denied line: %q", out)
	}
}

func TestStartupAuthorizationDetailGuidesAnonymousDisallowedUsers(t *testing.T) {
	anonFailure := engine.Failure{Code: engine.FailureRelayAnonymousDisallowed}
	officialAuth := &engine.ShareAuthorization{Kind: engine.ShareOfficialAuthorization}

	t.Run("user without account renders canonical registration guidance through humanoutput", func(t *testing.T) {
		eng, err := engine.New(engine.Config{
			Network: &networkconfig.Config{
				Authority: &account.Config{
					URL:   "https://api.example",
					Root:  [32]byte{1},
					Store: &account.MemoryStore{},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = eng.Close(t.Context()) }()
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr, application: eng}
		detail := app.startupAuthorizationDetail(officialAuth, anonFailure)
		runtime, err := app.newCommandRuntime(commandShare, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		runtime.StageCommandFailureWithOverride(ExitNetwork, anonFailure, detail)
		runtime.Close()
		if got := stderr.String(); !strings.Contains(got, "wind account register") || !strings.Contains(got, "wind account login") || strings.Count(got, "Error:") != 1 {
			t.Fatalf("no-account anonymous_disallowed output = %q, want single registration/login error", got)
		}
	})

	t.Run("user with existing account gets refresh guidance instead of registration", func(t *testing.T) {
		store := &account.MemoryStore{}
		if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
			record.Credential = &account.Credential{
				Account: [16]byte{1},
				ID:      [16]byte{2},
				Secret:  "secret",
			}
			return record, nil
		}); err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(engine.Config{
			Network: &networkconfig.Config{
				Authority: &account.Config{
					URL:   "https://api.example",
					Root:  [32]byte{1},
					Store: store,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = eng.Close(t.Context()) }()
		postDialErr := &relayset.RegistrationFailure{
			URL: "https://eu1.example",
			Cause: &relayset.AuthorizationError{
				State: relayset.AuthorizationAnonymousDisallowed,
				Cause: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			},
		}
		classified := classifyFailure(postDialErr)
		if classified.Code != engine.FailureRelayAnonymousDisallowed {
			t.Fatalf("classifyFailure(postDialErr) = %+v, want FailureRelayAnonymousDisallowed", classified)
		}
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr, application: eng}
		detail := app.startupAuthorizationDetail(officialAuth, classified)
		runtime, err := app.newCommandRuntime(commandShare, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		runtime.StageCommandFailureWithOverride(ExitNetwork, classified, detail)
		runtime.Close()
		got := stderr.String()
		if !strings.Contains(got, "wind account refresh") || strings.Contains(got, "wind account register") || strings.Contains(strings.ToLower(got), "anonymous fallback") {
			t.Fatalf("existing-account anonymous_disallowed output = %q, want plain-language refresh guidance without register or internal jargon", got)
		}
	})
}

type failingShareRelays struct {
	cliShareRelays
	waitErr error
}

func (relays *failingShareRelays) WaitReady(context.Context) error { return relays.waitErr }
func (*failingShareRelays) StopRecovery()                          {}
func (*failingShareRelays) Cleanup(context.Context) error          { return nil }

func TestSelfHostedRelayAccessDeniedDoesNotReportOfficialAccountDenial(t *testing.T) {
	store := &account.MemoryStore{}
	if _, err := store.Update(t.Context(), func(record account.Record) (account.Record, error) {
		record.Denial = "abuse_hold"
		return record, nil
	}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(file, []byte("self hosted"), 0o600); err != nil {
		t.Fatal(err)
	}
	const selfHostedURL = "https://self.example"
	relays := &failingShareRelays{
		waitErr: &relayset.RegistrationFailure{
			URL:   selfHostedURL,
			Cause: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
		},
	}
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout,
		Stderr: &stderr,
		Stdin:  strings.NewReader(""),
		engineConfig: engine.Config{
			Network: &networkconfig.Config{
				Authority: &account.Config{
					URL:   "https://api.example",
					Root:  [32]byte{1},
					Store: store,
				},
			},
			Share: engine.ShareDependencies{
				Relays: func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) {
					return relays, nil
				},
				PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
			},
		},
	}
	code := app.Run(t.Context(), []string{"share", file, "--relay", selfHostedURL, "--front-url", "https://front.example"})
	if code != ExitNetwork || stdout.Len() != 0 {
		t.Fatalf("exit=%d want=%d stdout=%q stderr=%q", code, ExitNetwork, stdout.String(), stderr.String())
	}
	out := stderr.String()
	if !strings.Contains(out, "Relay access was denied.") {
		t.Fatalf("stderr = %q, want relay access denied error", out)
	}
	if strings.Contains(out, "Official-service access denied") || strings.Contains(out, "abuse_hold") {
		t.Fatalf("self-hosted relay failure leaked official account denial: %q", out)
	}
}
