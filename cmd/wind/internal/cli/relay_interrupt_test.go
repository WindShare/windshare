package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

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
			var approvals, confirmations, cancellations atomic.Int32
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var reply any = struct{}{}
				switch r.URL.Path {
				case "/.well-known/windshare":
					reply = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
				case "/api/enrollments":
					approvals.Add(1)
					reply = map[string]any{"enrollment_id": "device", "user_code": "CODE", "verification_uri_complete": relayURL + "/approve",
						"expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
				case "/api/enrollments/claim":
					reply = map[string]string{"credential_id": "device", "access_key": "fixture-key"}
				case "/api/enrollments/installed":
					if confirmations.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
				case "/api/enrollments/cancel":
					cancellations.Add(1)
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			app, _, stderr := newRelayTestApp(t, server.Client())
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
			if err != nil || code != ExitFailure || confirmations.Load() != 1 || len(saved.Profiles) != 0 {
				t.Fatalf("expected interruption before local commit: code=%d err=%v output=%s", code, err, stderr)
			}
			if tc.abandon {
				if saved.HasPendingInstallation(relayURL) || cancellations.Load() != 1 {
					t.Fatal("Ctrl+C did not abandon the active installation")
				}
				return
			}
			if !saved.HasPendingInstallation(relayURL) || cancellations.Load() != 0 {
				t.Fatal("process termination discarded the claimed credential")
			}
			app.engineConfig.RelaySetup.Wait = nil
			if code := app.Run(t.Context(), args); code != ExitOK || approvals.Load() != 1 || confirmations.Load() != 2 || cancellations.Load() != 0 {
				t.Fatalf("repeat add did not resume the same installation: exit=%d output=%s", code, stderr)
			}
		})
	}
}
