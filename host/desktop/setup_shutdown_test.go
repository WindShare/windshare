package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func relayAwaitingConfirmation(t *testing.T, cancels *atomic.Int32) (string, <-chan struct{}) {
	t.Helper()
	installing := make(chan struct{})
	release := make(chan struct{})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var v any = struct{}{}
		switch r.URL.Path {
		case "/.well-known/windshare":
			v = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			v = map[string]any{"enrollment_id": "first", "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
		case "/api/enrollments/claim":
			v = map[string]string{"credential_id": "first", "access_key": "fixture-key"}
		case "/api/enrollments/installed":
			close(installing)
			<-release
		case "/api/enrollments/cancel":
			cancels.Add(1)
		default:
			t.Errorf("unexpected %v", r.URL)
		}
		_ = json.NewEncoder(w).Encode(v)
	}))
	t.Cleanup(relay.Close)
	t.Cleanup(func() { close(release) })
	return relay.URL, installing
}

func TestSetupInterruptionAfterClaim(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stop            Request
		wantRevocations int32
	}{
		{"shutdown", Request{}, 0},
		{"cancel share", Request{Command: "cancel", OperationID: createRequest().OperationID}, 0},
		{"cancel setup", Request{Command: "cancel_setup", SetupID: setupRequest().Setup.ID}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancels atomic.Int32
			address, installing := relayAwaitingConfirmation(t, &cancels)
			cfg := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "cfg.json")}
			store := relaysetup.FileStore{Settings: cfg}
			app := pairingApp(t, cfg, relaysetup.Dependencies{})
			setup := setupRequest()
			setup.Setup.RelayURL, setup.Setup.FrontURL = address, ""
			if tc.stop.Command == "" {
				setup.OperationID = ""
			} else {
				app.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
					return nil, engine.ErrNetworkUnavailable
				}
				if reply := app.execute(createRequest()); reply.Error != nil {
					t.Fatal(reply.Error)
				}
				awaitShare(t, app, setup.OperationID, func(s Share) bool { return s.State == AwaitingNetwork })
			}
			if reply := app.execute(setup); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			select {
			case <-installing:
			case <-time.After(5 * time.Second):
				t.Fatal(app.snapshot().Setup)
			}
			if before, err := store.Load(); err != nil || !before.HasPendingInstallation(address) {
				t.Fatalf("no claim at confirmation: %v", err)
			}
			if tc.stop.Command == "" {
				if outcome := app.close(); outcome.Err != nil {
					t.Fatal(outcome.Err)
				}
			} else if reply := app.execute(tc.stop); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			app.work.Wait()
			after, err := store.Load()
			pending := after.HasPendingInstallation(address)
			if err != nil || len(after.Profiles) != 0 || pending != (tc.wantRevocations == 0) || cancels.Load() != tc.wantRevocations {
				t.Fatalf("pending=%t revocations=%d profiles=%d err=%v", pending, cancels.Load(), len(after.Profiles), err)
			}
		})
	}
}
