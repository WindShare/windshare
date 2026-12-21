package desktop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestDesktopRevocationOutlivesReplacement(t *testing.T) {
	for _, initialStatus := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(initialStatus), func(t *testing.T) {
			var enrollments, received atomic.Int32
			var originalSecret atomic.Value
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin := "http://" + r.Host
				var body map[string]string
				if r.Method == http.MethodPost && json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("invalid request body")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				id := body["enrollment_id"]
				var reply any
				switch r.URL.Path {
				case "/.well-known/windshare":
					reply = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
				case "/api/enrollments":
					id = "replacement"
					if enrollments.Add(1) == 1 {
						id = "original"
					}
					reply = map[string]any{"enrollment_id": id, "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
				case "/api/enrollments/claim":
					if id == "original" {
						originalSecret.Store(body["claim_secret"])
					}
					reply = map[string]string{"credential_id": id, "access_key": id + "-key"}
				case "/api/enrollments/installed":
					reply = "unconfirmed"
				case "/api/enrollments/cancel":
					if id != "original" || body["claim_secret"] == "" || body["claim_secret"] != originalSecret.Load() {
						t.Error("revocation did not use the retired claim")
					}
					if received.Add(1) == 1 {
						w.WriteHeader(initialStatus)
					}
					reply = map[string]bool{"ok": true}
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			t.Cleanup(relay.Close)

			// Block before the HTTP client can write any bytes. The pairing task
			// must finish without waiting for this console or cancelling its request.
			allowWrite := make(chan struct{})
			network := relaysetup.NewNetwork(&http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
				if r.URL.Path == "/api/enrollments/cancel" {
					select {
					case <-allowWrite:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
				}
				return nil, nil
			}})
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			app := pairingApp(t, store, relaysetup.Dependencies{Network: network})
			input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			submitPairing(t, app, input)
			app.work.Wait()
			original := app.snapshot().Setup.InterruptedInstallation.Attempt
			input.ID = "restart"
			input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.RestartInstallation, Attempt: original}
			submitPairing(t, app, input)
			replacement := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return s.Setup.ID == input.ID && s.Setup.State == "failed"
			}).Setup
			if replacement.Error == nil || !replacement.RevocationPending || received.Load() != 0 || replacement.InterruptedInstallation.Attempt == "" ||
				replacement.InterruptedInstallation.Attempt == original {
				t.Fatal("replacement did not finish independently of the pending revocation")
			}
			close(allowWrite)
			app.work.Wait()
			pending := initialStatus != http.StatusOK
			if view := app.snapshot().Setup; view.RevocationPending != pending || received.Load() != 1 ||
				view.Error == nil || view.Error.Code != replacement.Error.Code || view.InterruptedInstallation != replacement.InterruptedInstallation {
				t.Fatalf("unexpected settlement: received=%d pending=%t", received.Load(), view.RevocationPending)
			}

			// Reopen the on-disk state as a new process would. A successful
			// retry must retire only the receipt, preserving the replacement.
			reopened := relaysetup.New(relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}})
			check := func(wantPending bool) {
				t.Helper()
				view, err := reopened.Recovery()
				if err != nil || len(view.Relays) != 1 || view.Relays[0].RevocationPending != wantPending ||
					view.Relays[0].Installation == nil || *view.Relays[0].Installation != replacement.InterruptedInstallation {
					t.Fatalf("recovery changed the replacement or lost the receipt: %v", err)
				}
			}
			check(pending)
			if err := reopened.RetryRevocations(t.Context(), relay.URL); err != nil {
				t.Fatal(err)
			}
			check(false)
			want := int32(1)
			if pending {
				want++
			}
			if received.Load() != want || enrollments.Load() != 2 {
				t.Fatalf("received=%d enrollments=%d", received.Load(), enrollments.Load())
			}
		})
	}
}
