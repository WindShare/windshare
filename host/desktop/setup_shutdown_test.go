package desktop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestShutdownPreservesClaimUntilNextInstallationAttempt(t *testing.T) {
	var cancels atomic.Int32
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
	defer relay.Close()
	defer close(release)
	cfg := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "cfg.json")}
	app := pairingApp(t, cfg, relaysetup.Dependencies{})
	input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
	submitPairing(t, app, input)
	select {
	case <-installing:
	case <-time.After(5 * time.Second):
		t.Fatal(app.snapshot().Setup)
	}
	store := relaysetup.FileStore{Settings: cfg}
	before, err := store.Load()
	if err != nil || !before.HasPendingInstallation(relay.URL) {
		t.Fatal(err)
	}
	outcome := app.close()
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Err != nil || !after.HasPendingInstallation(relay.URL) || cancels.Load() != 0 {
		t.Fatalf("shutdown discarded an unconfirmed installation: cancels=%d error=%v", cancels.Load(), outcome.Err)
	}
}
