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

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func pairingApp(t *testing.T, store relayconfig.FileStore, deps relaysetup.Dependencies) *Application {
	t.Helper()
	deps.Store = relaysetup.FileStore{Settings: store}
	e, err := engine.New(engine.Config{RelaySetup: deps})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	setup := newNativeSetup(store, e)
	a, _, _ := fixture(t)
	a.deps.setup, a.deps.stopSetup, a.deps.load = setup.run, setup.stop, store.Load
	return a
}

func submitPairing(t *testing.T, a *Application, input SetupInput) {
	t.Helper()
	if reply := a.execute(Request{Command: "configure", Setup: &input}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
}

func TestDesktopShutdownSettlesOnlyUnclaimedApprovals(t *testing.T) {
	for _, scenario := range []string{"approval", "installing", "proxy-auth", "explicit-cancel", "switched-during-approval"} {
		t.Run(scenario, func(t *testing.T) {
			var starts, claims, cancels, installs atomic.Int32
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin := "http://" + r.Host
				var reply any
				switch r.URL.Path {
				case "/.well-known/windshare":
					reply = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
				case "/api/enrollments":
					starts.Add(1)
					reply = map[string]any{"enrollment_id": "original", "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
				case "/api/enrollments/claim":
					claims.Add(1)
					if scenario == "approval" {
						w.WriteHeader(http.StatusAccepted)
						reply = map[string]any{"error": "authorization_pending", "retry_after_ms": 1000}
					} else {
						reply = map[string]string{"credential_id": "device", "access_key": "claimed-key"}
					}
				case "/api/enrollments/cancel":
					cancels.Add(1)
					reply = struct{}{}
				case "/api/enrollments/installed":
					installs.Add(1)
					reply = struct{}{}
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer relay.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "proxy-auth" || scenario == "switched-during-approval" {
					w.WriteHeader(http.StatusProxyAuthRequired)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer proxy.Close()
			proxyURL, err := url.Parse(proxy.URL)
			if err != nil {
				t.Fatal(err)
			}
			network := relaysetup.NewNetwork(&http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
				if r.URL.Path == "/api/enrollments/installed" || (scenario == "switched-during-approval" && r.URL.Path == "/api/enrollments/claim") {
					return proxyURL, nil
				}
				return nil, nil
			}})
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			waiting := make(chan struct{})
			a := pairingApp(t, store, relaysetup.Dependencies{Network: network, Wait: func(ctx context.Context, _ time.Duration) error {
				close(waiting)
				<-ctx.Done()
				return ctx.Err()
			}})
			input := SetupInput{ID: "pair", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			submitPairing(t, a, input)
			if scenario == "proxy-auth" || scenario == "switched-during-approval" {
				a.work.Wait()
				if view := a.snapshot().Setup; view.Recovery != relaysetup.RecoveryContinue || !view.SuggestAccessKey || view.Error == nil || view.Error.Code != "setup_proxy_auth" {
					t.Fatal("missing pairing recovery or key alternative", view)
				}
			} else {
				select {
				case <-waiting:
				case <-time.After(3 * time.Second):
					t.Fatal("did not enter backoff")
				}
			}
			if scenario == "switched-during-approval" {
				submitPairing(t, a, SetupInput{ID: "frontend", FrontURL: "https://new-front.example"})
				a.work.Wait()
				if view := a.snapshot().Setup; !view.FrontendSaved || view.SuggestAccessKey {
					t.Fatal("independent frontend edit inherited pairing failure", view)
				}
			}
			if scenario == "explicit-cancel" {
				if reply := a.execute(Request{Command: "cancel_setup", SetupID: input.ID}); reply.Error != nil {
					t.Fatal(reply.Error)
				}
			}
			if err := a.close().Err; err != nil {
				t.Fatal(err)
			}
			saved, err := (relaysetup.FileStore{Settings: store}).Load()
			if err != nil || len(saved.Profiles) != 0 {
				t.Fatal("unexpected shutdown commit", err)
			}
			if scenario == "approval" || scenario == "switched-during-approval" || scenario == "explicit-cancel" {
				if cancels.Load() != 1 || saved.PendingFor(relay.URL) != nil {
					t.Fatal("abandoned setup survived shutdown")
				}
				return
			}
			if cancels.Load() != 0 || saved.PendingFor(relay.URL) == nil {
				t.Fatal("shutdown abandoned a claimed key")
			}
			restarted := pairingApp(t, store, relaysetup.Dependencies{})
			input.RelayURL += "/"
			submitPairing(t, restarted, input)
			restarted.work.Wait()
			current, err := store.Load()
			if err != nil || len(current.Profiles) != 1 || current.Profiles[0].AccessKey != "claimed-key" || starts.Load() != 1 || claims.Load() != 1 || installs.Load() != 1 {
				t.Fatal("restart failed to finish the original installation exactly once", err)
			}
		})
	}
}

func TestDesktopFullImportAllowsExistingKeyAfterShutdown(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	app := pairingApp(t, store, relaysetup.Dependencies{})
	input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
	submitPairing(t, app, input)
	app.work.Wait()
	if app.snapshot().Setup.Recovery != relaysetup.RecoveryContinue {
		t.Fatal("expected a paused installation")
	}
	imported := relayconfig.Config{FrontURL: "https://new.example", Profiles: []relayprofile.Candidate{{PublicURL: "https://other.example"}}}
	if err := store.Replace(imported); err != nil {
		t.Fatal(err)
	}
	if err := app.close().Err; err != nil {
		t.Fatal(err)
	}
	restarted := pairingApp(t, store, relaysetup.Dependencies{})
	input.ID, input.AccessKey = "manual", "manual-key"
	submitPairing(t, restarted, input)
	restarted.work.Wait()
	view := restarted.snapshot().Setup
	if !view.RelaySaved || !view.RevocationPending || view.Recovery != "" || cancellations.Load() != 0 {
		t.Fatal("obsolete pairing blocked manual setup or waited for the console", view)
	}
	saved, err := store.Load()
	if err != nil || saved.FrontURL != imported.FrontURL || len(saved.Profiles) != 2 || saved.Profiles[1].AccessKey != input.AccessKey {
		t.Fatal("manual setup displaced the import", err)
	}
}

func TestDesktopPausedPairingAllowsAnotherRelayAndExplicitKeySwitchAfterRestart(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	app := pairingApp(t, store, relaysetup.Dependencies{})
	a := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
	submitPairing(t, app, a)
	app.work.Wait()
	receipt := app.snapshot().Setup.receipt
	b := SetupInput{ID: "second", RelayURL: other.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "second-key"}
	submitPairing(t, app, b)
	app.work.Wait()
	if !app.snapshot().Setup.RelaySaved || receipt.OperationID == "" {
		t.Fatal("unrelated key was blocked")
	}
	if err := app.close().Err; err != nil {
		t.Fatal(err)
	}

	restarted := pairingApp(t, store, relaysetup.Dependencies{})
	a.ID, a.AccessKey = "import", "manual-key"
	submitPairing(t, restarted, a)
	restarted.work.Wait()
	offer := restarted.snapshot().Setup
	if offer.Recovery != relaysetup.RecoveryReplace || offer.Error == nil || offer.Error.Code != "setup_replace" ||
		offer.replacement.Target() != receipt || cancellations.Load() != 0 {
		t.Fatal("ordinary key submission should expose only an explicit replacement", offer)
	}
	a.ID, a.ReplaceSetupID, a.AccessKey = "invalid", offer.ID, "invalid key"
	submitPairing(t, restarted, a)
	restarted.work.Wait()
	rejected := restarted.snapshot().Setup
	if rejected.Recovery != relaysetup.RecoveryReplace || rejected.replacement != offer.replacement ||
		rejected.receipt.OperationID != "" || rejected.Error == nil || rejected.Error.Code == "setup_replace" || cancellations.Load() != 0 {
		t.Fatal("a failed switch must report the key error without acquiring the observed pairing", rejected)
	}
	a.ID, a.ReplaceSetupID, a.AccessKey = "switch", rejected.ID, "manual-key"
	submitPairing(t, restarted, a)
	restarted.work.Wait()
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.PendingFor(relay.URL) != nil || len(saved.Profiles) != 2 || saved.Profiles[0].AccessKey != b.AccessKey ||
		saved.Profiles[1].AccessKey != a.AccessKey || cancellations.Load() != 1 || !restarted.snapshot().Setup.RevocationPending {
		t.Fatal("switch lost another relay or failed to retire the original pairing", err)
	}
}

func TestDesktopProfileConflictKeepsCancelRecoveryAfterRelayRemoval(t *testing.T) {
	var installs, cancels atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var reply any
		switch r.URL.Path {
		case "/.well-known/windshare":
			reply = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			reply = map[string]any{"enrollment_id": "reauth", "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
		case "/api/enrollments/claim":
			reply = map[string]string{"credential_id": "new-device", "access_key": "new-key"}
		case "/api/enrollments/installed":
			installs.Add(1)
			reply = "unexpected response"
		case "/api/enrollments/cancel":
			cancels.Add(1)
			reply = struct{}{}
		default:
			t.Errorf("unexpected setup endpoint %s", r.URL.Path)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer relay.Close()

	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	if err := store.Replace(relayconfig.Config{
		Profiles: []relayprofile.Candidate{{PublicURL: relay.URL, AccessKey: "old-key"}},
	}); err != nil {
		t.Fatal(err)
	}
	app := pairingApp(t, store, relaysetup.Dependencies{})
	submitPairing(t, app, SetupInput{ID: "reauth", RelayURL: relay.URL, RelayOperation: relaysetup.AuthorizeDevice})
	app.work.Wait()
	if view := app.snapshot().Setup; view.Recovery != relaysetup.RecoveryContinue || installs.Load() != 1 {
		t.Fatalf("reauthorization did not pause during installation: %+v installs=%d", view, installs.Load())
	}

	submitPairing(t, app, SetupInput{ID: "remove", Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: relay.URL}})
	app.work.Wait()
	if view := app.snapshot().Setup; !view.RelayRemoved {
		t.Fatalf("relay removal did not commit: %+v", view)
	}

	// Resuming after removing the relay creates a profile conflict; desktop must
	// still acquire RecoveryCancel so the user can cancel without deadlocking.
	submitPairing(t, app, SetupInput{ID: "add-again", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile})
	app.work.Wait()
	conflict := app.snapshot().Setup
	if conflict.State != "failed" || conflict.Recovery != relaysetup.RecoveryCancel ||
		conflict.Error == nil || conflict.Error.Code != "setup_settings_changed_pending" ||
		conflict.receipt.OperationID == "" || conflict.receipt.ResumeCount != 1 || installs.Load() != 1 {
		t.Fatalf("profile conflict lost cancel recovery or retried network: %+v installs=%d", conflict, installs.Load())
	}

	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "add-again"}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || app.snapshot().Setup.State != "cancelled" || cancels.Load() != 1 || saved.PendingFor(relay.URL) != nil {
		t.Fatalf("cancel_setup did not retire conflicting pairing: state=%+v cancels=%d pending=%+v err=%v",
			app.snapshot().Setup, cancels.Load(), saved.PendingFor(relay.URL), err)
	}
}

func TestDesktopProfileConflictAllowsExplicitKeyReplacementAfterRelayRemoval(t *testing.T) {
	var installs, cancels atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var reply any
		switch r.URL.Path {
		case "/.well-known/windshare":
			reply = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			reply = map[string]any{"enrollment_id": "reauth", "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
		case "/api/enrollments/claim":
			reply = map[string]string{"credential_id": "new-device", "access_key": "claimed-key"}
		case "/api/enrollments/installed":
			installs.Add(1)
			reply = "unexpected response"
		case "/api/enrollments/cancel":
			cancels.Add(1)
			reply = struct{}{}
		default:
			t.Errorf("unexpected setup endpoint %s", r.URL.Path)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer relay.Close()

	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	if err := store.Replace(relayconfig.Config{
		Profiles: []relayprofile.Candidate{{PublicURL: relay.URL, AccessKey: "old-key"}},
	}); err != nil {
		t.Fatal(err)
	}
	app := pairingApp(t, store, relaysetup.Dependencies{})
	submitPairing(t, app, SetupInput{ID: "reauth", RelayURL: relay.URL, RelayOperation: relaysetup.AuthorizeDevice})
	app.work.Wait()
	paused := app.snapshot().Setup
	if paused.Recovery != relaysetup.RecoveryContinue || installs.Load() != 1 {
		t.Fatalf("reauthorization did not pause during installation: %+v installs=%d", paused, installs.Load())
	}

	submitPairing(t, app, SetupInput{ID: "remove", Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: relay.URL}})
	app.work.Wait()
	if view := app.snapshot().Setup; !view.RelayRemoved {
		t.Fatalf("relay removal did not commit: %+v", view)
	}

	// Submitting an access key after removing the relay must offer an explicit
	// conflict replacement instead of trapping desktop in RecoveryBlocked.
	submitPairing(t, app, SetupInput{ID: "add-key", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "manual-key"})
	app.work.Wait()
	offer := app.snapshot().Setup
	if offer.Recovery != relaysetup.RecoveryReplace || offer.Error == nil || offer.Error.Code != "setup_replace_conflict" ||
		offer.replacement.Target() != paused.receipt || cancels.Load() != 0 {
		t.Fatalf("profile conflict key submit did not offer conflict replacement: %+v cancels=%d", offer, cancels.Load())
	}

	// A rejected replacement key keeps the conflict replacement offer intact.
	submitPairing(t, app, SetupInput{ID: "bad-key", ReplaceSetupID: offer.ID, RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "invalid key"})
	app.work.Wait()
	rejected := app.snapshot().Setup
	if rejected.Recovery != relaysetup.RecoveryReplace || rejected.replacement != offer.replacement ||
		rejected.Error == nil || rejected.Error.Code == "setup_replace_conflict" || cancels.Load() != 0 {
		t.Fatalf("rejected conflict replacement lost offer: %+v cancels=%d", rejected, cancels.Load())
	}

	// Confirming with a valid key commits the profile and retires the old pairing.
	submitPairing(t, app, SetupInput{ID: "confirm-key", ReplaceSetupID: rejected.ID, RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "manual-key"})
	app.work.Wait()
	done := app.snapshot().Setup
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || !done.RelaySaved || done.RevocationPending || cancels.Load() != 1 ||
		saved.PendingFor(relay.URL) != nil || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "manual-key" {
		t.Fatalf("conflict replacement failed: view=%+v cancels=%d profiles=%+v pending=%v err=%v",
			done, cancels.Load(), saved.Profiles, saved.PendingFor(relay.URL), err)
	}
}
