package desktop

import (
	"context"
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

func TestAbandonmentReleasesSetupBeforeRevocation(t *testing.T) {
	for _, phase := range []string{"recovery", "installing", "before publication"} {
		t.Run(phase, func(t *testing.T) {
			var cancellations atomic.Int32
			relay := installationRelay(t, &cancellations, "unconfirmed", http.StatusOK)
			other := installationRelay(t, &cancellations, struct{}{}, http.StatusOK)
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			installing, revoking, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var attempts atomic.Int32
			network := relaysetup.NewNetwork(&http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
				switch r.URL.Path {
				case "/api/enrollments/installed":
					if phase == "installing" {
						close(installing)
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
				case "/api/enrollments/cancel":
					if attempts.Add(1) == 1 {
						close(revoking)
						select {
						case <-release:
							if phase == "recovery" {
								return nil, context.DeadlineExceeded
							}
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
				}
				return nil, nil
			}})
			app := pairingApp(t, store, relaysetup.Dependencies{Network: network})
			input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			cancel := func() {
				if reply := app.execute(Request{Command: "cancel_setup", SetupID: "first"}); reply.Error != nil {
					t.Error(reply.Error)
				}
			}
			if phase == "before publication" {
				run := app.deps.setup
				app.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
					result, err := run(ctx, input, progress)
					if result.uncommittedAttempt != "" {
						cancel()
					}
					return result, err
				}
			}
			submitPairing(t, app, input)
			switch phase {
			case "recovery":
				app.work.Wait()
				input.ID = "discard"
				input.InstallationDecision = relaysetup.InstallationDecision{
					Action: relaysetup.AbandonInstallation, Attempt: app.snapshot().Setup.InterruptedInstallation.Attempt,
				}
				submitPairing(t, app, input)
			case "installing":
				select {
				case <-installing:
					cancel()
				case <-time.After(5 * time.Second):
					t.Fatal("missing activation")
				}
			}
			select {
			case <-revoking:
			case <-time.After(5 * time.Second):
				t.Fatal("missing revocation")
			}
			discarded := waitSnapshotCondition(t, app, func(s Snapshot) bool { return s.Setup.State == "cancelled" })
			if discarded.Setup.RelaySaved || !discarded.Setup.RevocationPending || discarded.Setup.Error != nil {
				t.Fatal("local abandonment did not settle independently", discarded.Setup)
			}
			// A fresh process sees the durable receipt. This host must not
			// invite a retry while it already owns the request.
			reopened := relaysetup.New(relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}})
			saved, err := reopened.Recovery()
			if err != nil || len(saved.Relays) != 1 || saved.Relays[0].Installation != nil || len(saved.Relays[0].Revocations) != 1 {
				t.Fatal("missing durable retirement", saved, err)
			}
			if view, err := app.deps.relayRecovery(); err != nil || len(view.Relays) != 0 {
				t.Fatal("in-flight receipt offered for retry", view, err)
			}
			submitPairing(t, app, SetupInput{ID: "second", RelayURL: other.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "other-key"})
			before := waitSnapshotCondition(t, app, func(s Snapshot) bool { return s.Setup.ID == "second" && s.Setup.RelaySaved })
			if phase == "installing" {
				if err := app.close().Err; err != nil {
					t.Fatal(err)
				}
				if err := reopened.RetryRevocations(t.Context(), saved.Relays[0].Revocations); err != nil || cancellations.Load() != 1 {
					t.Fatal("shutdown lost the pending receipt or leaked its lease", err)
				}
				return
			}
			close(release)
			app.work.Wait()
			after := app.snapshot()
			if after.Setup != before.Setup || after.RelayRecoveryRevision <= before.RelayRecoveryRevision {
				t.Fatal("settlement did not independently refresh recovery", after.Setup)
			}
			if phase == "recovery" {
				view, err := app.deps.relayRecovery()
				if err != nil || len(view.Relays) != 1 || view.Relays[0].RelayURL != relay.URL || len(view.Relays[0].Revocations) != 1 {
					t.Fatal("failed revocation not retryable on original relay", view, err)
				}
				if err := app.deps.retryRelayRevocations(t.Context(), view.Relays[0].Revocations); err != nil {
					t.Fatal(err)
				}
			}
			if view, err := reopened.Recovery(); err != nil || len(view.Relays) != 0 || cancellations.Load() != 1 {
				t.Fatal("receipt not settled exactly once", view, err)
			}
		})
	}
}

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
			check := func(wantPending bool) []relaysetup.RevocationRef {
				t.Helper()
				view, err := reopened.Recovery()
				if err != nil || len(view.Relays) != 1 || (len(view.Relays[0].Revocations) != 0) != wantPending ||
					view.Relays[0].Installation == nil || *view.Relays[0].Installation != replacement.InterruptedInstallation {
					t.Fatalf("recovery changed the replacement or lost the receipt: %v", err)
				}
				return view.Relays[0].Revocations
			}
			if refs := check(pending); len(refs) != 0 {
				if err := reopened.RetryRevocations(t.Context(), refs); err != nil {
					t.Fatal(err)
				}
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
