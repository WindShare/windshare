package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type relayInstallationCalls struct {
	approvals, confirmations, cancellations atomic.Int32
}

func interruptFirstRelayInstallation(t *testing.T, relayURL string) (*http.Client, *relayInstallationCalls) {
	t.Helper()
	calls := &relayInstallationCalls{}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reply any = struct{}{}
		switch r.URL.Path {
		case "/.well-known/windshare":
			reply = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
		case "/api/enrollments":
			calls.approvals.Add(1)
			reply = map[string]any{"enrollment_id": "device", "user_code": "CODE", "verification_uri_complete": relayURL + "/approve",
				"expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
		case "/api/enrollments/claim":
			reply = map[string]string{"credential_id": "device", "access_key": "fixture-key"}
		case "/api/enrollments/installed":
			if calls.confirmations.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/api/enrollments/cancel":
			calls.cancellations.Add(1)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	return server.Client(), calls
}

func printedRelayTarget(t *testing.T, output, action string) string {
	t.Helper()
	_, rest, found := strings.Cut(output, "wind relay "+action+" ")
	args := strings.Fields(rest)
	if !found || len(args) == 0 || strings.Contains(args[0], "://") {
		t.Fatalf("missing a copyable %s reference in %q", action, output)
	}
	return args[0]
}

func TestRelayRecoveryAfterRemoval(t *testing.T) {
	const url = "https://relay.example"
	client, calls := interruptFirstRelayInstallation(t, url)
	app, _, stderr := newRelayTestApp(t, client)
	app.engineConfig.RelaySetup.Wait = func(context.Context, time.Duration) error { return context.Canceled }
	run := func(expected int, args ...string) string {
		t.Helper()
		stderr.Reset()
		if code := app.Run(t.Context(), append([]string{"relay"}, args...)); code != expected {
			t.Fatalf("relay %s exit=%d output=%s", args[0], code, stderr)
		}
		return stderr.String()
	}
	run(ExitOK, "add", url, "--access-key", "initial-key")
	run(ExitFailure, "onboard", url, "--no-browser")
	resume := "wind relay add " + url
	var cancel string
	if out := run(ExitFailure, "add", url, "--anonymous"); !strings.Contains(out, resume) {
		t.Fatalf("unchanged profile lost the resume command: %s", out)
	}
	run(ExitOK, "remove", url)
	for _, args := range [][]string{{"add", url, "--access-key", "other-key"}, {"add", url}, {"onboard", url, "--no-browser"}} {
		out := run(ExitFailure, args...)
		cancel = printedRelayTarget(t, out, "cancel")
		if strings.Contains(out, resume) || strings.Contains(out, "Repeat the command") {
			t.Errorf("incorrect recovery commands after removal: %s", out)
		}
	}
	saved, err := app.engineConfig.RelaySetup.Store.Load()
	if err != nil || saved.ProfileNumber(url) != 0 || !saved.HasPendingInstallation(url) ||
		calls.approvals.Load() != 1 || calls.confirmations.Load() != 1 || calls.cancellations.Load() != 0 {
		t.Fatalf("recovery changed the profile or consumed the pending installation: %v", err)
	}
	run(ExitOK, "cancel", cancel)
	if calls.cancellations.Load() != 1 {
		t.Fatal("printed cancel did not release the displayed approval")
	}
}

func TestRelayCommandsDistinguishCurrentPairingFromPrintedRetries(t *testing.T) {
	const url = "https://relay.example"
	client, calls := interruptFirstRelayInstallation(t, url)
	app, _, stderr := newRelayTestApp(t, client)
	app.engineConfig.RelaySetup.Wait = func(context.Context, time.Duration) error { return context.Canceled }
	run := func(expected int, args ...string) string {
		t.Helper()
		stderr.Reset()
		if code := app.Run(t.Context(), append([]string{"relay"}, args...)); code != expected {
			t.Fatalf("relay %s exit=%d output=%s", args[0], code, stderr)
		}
		return stderr.String()
	}
	first := printedRelayTarget(t, run(ExitFailure, "onboard", url, "--no-browser"), "cancel")
	app.engineConfig.RelaySetup.Network = failingRelayNetwork(context.DeadlineExceeded)
	retry := printedRelayTarget(t, run(ExitFailure, "cancel", url), "cleanup")
	saved := run(ExitOK, "add", url, "--access-key", "manual-key")
	if printedRelayTarget(t, saved, "cleanup") != retry {
		t.Fatal("saving the relay changed the scope of the retry")
	}
	app.engineConfig.RelaySetup.Network = relayTestNetwork(client)
	run(ExitOK, "cleanup", retry)
	if calls.cancellations.Load() != 1 {
		t.Fatal("the pending grant was not revoked")
	}

	client, calls = interruptFirstRelayInstallation(t, url)
	app.engineConfig.RelaySetup.Network = relayTestNetwork(client)
	second := printedRelayTarget(t, run(ExitFailure, "onboard", url, "--no-browser"), "cancel")
	run(ExitFailure, "cancel", first)
	if first == second || calls.cancellations.Load() != 0 {
		t.Fatal("stale pairing reference reached the new grant")
	}
	run(ExitOK, "cancel", url)
	if calls.cancellations.Load() != 1 {
		t.Fatal("address did not select the current pairing")
	}
}

func TestRelayInstallationTermination(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, tc := range []struct {
		signal  os.Signal
		abandon bool
	}{
		{syscall.SIGHUP, false},
		{syscall.SIGTERM, false},
		{os.Interrupt, true},
	} {
		t.Run(tc.signal.String(), func(t *testing.T) {
			client, calls := interruptFirstRelayInstallation(t, relayURL)
			app, _, stderr := newRelayTestApp(t, client)
			signals := make(chan os.Signal, interruptSignalBuffer)
			// Interrupt the retry without relying on process signals or real backoff.
			app.engineConfig.RelaySetup.Wait = func(ctx context.Context, _ time.Duration) error {
				signals <- tc.signal
				<-ctx.Done()
				return ctx.Err()
			}
			args := []string{"relay", "add", relayURL, "--no-browser"}
			code := runCLIWithInterruptEscalation(signals, func(int) { t.Error("unexpected forced exit") },
				func(ctx context.Context) int { return app.Run(ctx, args) })
			saved, err := app.engineConfig.RelaySetup.Store.Load()
			if err != nil || code != ExitFailure || calls.confirmations.Load() != 1 || len(saved.Profiles) != 0 {
				t.Fatalf("expected interruption before local commit: code=%d err=%v output=%s", code, err, stderr)
			}
			if tc.abandon {
				if saved.HasPendingInstallation(relayURL) || calls.cancellations.Load() != 1 {
					t.Fatal("Ctrl+C did not abandon the active installation")
				}
				return
			}
			if !saved.HasPendingInstallation(relayURL) || calls.cancellations.Load() != 0 {
				t.Fatal("process termination discarded the claimed credential")
			}
			app.engineConfig.RelaySetup.Wait = nil
			if code := app.Run(t.Context(), args); code != ExitOK || calls.approvals.Load() != 1 || calls.confirmations.Load() != 2 || calls.cancellations.Load() != 0 {
				t.Fatalf("repeat add did not resume the same installation: exit=%d output=%s", code, stderr)
			}
		})
	}
}
