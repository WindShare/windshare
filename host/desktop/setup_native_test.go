package desktop

import (
	"context"
	"encoding/json"
	"errors"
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

func newTestNativeSetup(t *testing.T, store relayconfig.FileStore) nativeSetup {
	t.Helper()
	app, err := engine.New(engine.Config{
		RelaySetup: relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return newNativeSetup(store, app)
}

func TestNativeFrontendCommitInitializesMissingSettingsAndSurvivesRelayFailure(t *testing.T) {
	for _, relay := range []string{"", "invalid relay"} {
		t.Run(relay, func(t *testing.T) {
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			result, err := newTestNativeSetup(t, store).run(t.Context(), SetupInput{
				FrontURL: "https://chosen.example", RelayURL: relay, RelayOperation: relaysetup.AddProfile,
			}, nil)
			if !result.FrontendSaved || result.RelaySaved || (err != nil) != (relay != "") {
				t.Fatal("incorrect commit receipt", result, err)
			}
			saved, err := store.Load()
			if err != nil || saved.Validate() != nil || saved.FrontURL != "https://chosen.example" || len(saved.Profiles) != 0 {
				t.Fatal("first settings edit was not retained", saved, err)
			}
		})
	}
}

func TestNativeOpenRelayCanBeSavedBeforeAuthorizingTheDevice(t *testing.T) {
	const accessKey = "device-credential"
	var enrollments atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var response any
		switch r.URL.Path {
		case "/.well-known/windshare":
			response = map[string]any{"version": 1, "access": "open", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			enrollments.Add(1)
			response = map[string]any{
				"enrollment_id": "approval", "user_code": "ABCD-EFGH", "verification_uri_complete": origin + "/approve",
				"expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000,
			}
		case "/api/enrollments/claim":
			response = map[string]string{"access_key": accessKey, "credential_id": "device"}
		case "/api/enrollments/installed":
			response = map[string]bool{"ok": true}
		default:
			t.Errorf("unexpected setup request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	setup := newTestNativeSetup(t, store)
	input := SetupInput{RelayURL: server.URL, RelayOperation: relaysetup.AddProfile}
	result, err := setup.run(t.Context(), input, nil)
	if err != nil || !result.RelaySaved || enrollments.Load() != 0 {
		t.Fatal("anonymous addition initiated approval or failed to save", result, err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].ConsoleURL != server.URL || saved.Profiles[0].AccessKey != "" {
		t.Fatal("anonymous profile did not retain the console for later authorization", err)
	}
	input.RelayOperation = relaysetup.AuthorizeDevice
	var approvalURL string
	result, err = setup.run(t.Context(), input, func(progress relaysetup.Progress) {
		if progress.Approval != nil {
			approvalURL = progress.Approval.VerificationURL
		}
	})
	if err != nil || !result.RelaySaved || enrollments.Load() != 1 || approvalURL != server.URL+"/approve" {
		t.Fatal("explicit authorization did not complete device enrollment", result, err)
	}
	saved, err = store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != accessKey {
		t.Fatal("authorization did not update the saved relay's credential", err)
	}
}

func TestNativeCancellationRevokesPendingApprovalAndPreservesFrontend(t *testing.T) {
	var cancellations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var response any
		switch r.URL.Path {
		case "/.well-known/windshare":
			response = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			response = map[string]any{
				"enrollment_id": "approval", "user_code": "ABCD-EFGH",
				"verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000,
			}
		case "/api/enrollments/claim":
			w.WriteHeader(http.StatusBadRequest)
			response = map[string]any{"error": "authorization_pending", "retry_after_ms": 1000}
		case "/api/enrollments/cancel":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["enrollment_id"] != "approval" || body["claim_secret"] == "" {
				t.Error("cancellation lost enrollment authority", err)
			}
			cancellations.Add(1)
			response = map[string]bool{"ok": true}
		default:
			t.Errorf("unexpected setup request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	setup := newTestNativeSetup(t, store)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := setup.run(ctx, SetupInput{RelayURL: server.URL, RelayOperation: relaysetup.AddProfile, FrontURL: "https://chosen.example"}, func(progress relaysetup.Progress) {
		if progress.Approval != nil {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || !result.FrontendSaved || result.RelaySaved {
		t.Fatal("approval was not interrupted", result, err)
	}
	if err := setup.stop(t.Context(), result.receipt, relaysetup.AbandonPairing); err != nil {
		t.Fatal(err)
	}
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.PendingFor(server.URL) != nil || saved.FrontURL != "https://chosen.example" || len(saved.Profiles) != 0 || cancellations.Load() != 1 {
		t.Fatal("cancellation lost settings or retained approval", saved, err, cancellations.Load())
	}
}

func relayWithUnconfirmedInstallation(t *testing.T, cancellations *atomic.Int32) *httptest.Server {
	t.Helper()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		var reply any
		switch r.URL.Path {
		case "/.well-known/windshare":
			reply = map[string]any{"version": 1, "access": "restricted", "relay_url": origin, "console_url": origin}
		case "/api/enrollments":
			reply = map[string]any{"enrollment_id": "original", "user_code": "CODE", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
		case "/api/enrollments/claim":
			reply = map[string]string{"credential_id": "first", "access_key": "first-key"}
		case "/api/enrollments/installed":
			// A lost or malformed response cannot rule out remote activation.
			reply = "unexpected response"
		case "/api/enrollments/cancel":
			cancellations.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		default:
			t.Errorf("unexpected setup endpoint %s", r.URL.Path)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(first.Close)
	return first
}

func TestNativeKeySwitchBindsTheDisplayedPairing(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	setup := newTestNativeSetup(t, store)
	app, _, _ := fixture(t)
	app.deps.setup, app.deps.stopSetup, app.deps.load = setup.run, setup.stop, store.Load
	// The discovery response uses the equivalent spelling without a trailing slash.
	original := SetupInput{ID: "pair", RelayURL: relay.URL + "/", RelayOperation: relaysetup.AddProfile}
	if reply := app.execute(Request{Command: "configure", Setup: &original}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	failed := app.snapshot().Setup
	if failed.Recovery != relaysetup.RecoveryContinue || failed.receipt.OperationID == "" || failed.RelayURL != original.RelayURL {
		t.Fatal("not resumable", failed)
	}
	switchKey := SetupInput{ID: "switch", RelayURL: original.RelayURL, RelayOperation: original.RelayOperation,
		AccessKey: "manual-key", ReplaceSetupID: original.ID}
	for _, change := range []func(*SetupInput){
		func(i *SetupInput) { i.ReplaceSetupID = "" },
		func(i *SetupInput) { i.ReplaceSetupID = "stale" },
		func(i *SetupInput) { i.RelayURL += "other" },
		func(i *SetupInput) { i.AccessKey = "" },
		func(i *SetupInput) { i.FrontURL = "https://other.example" },
	} {
		invalid := switchKey
		change(&invalid)
		if reply := app.execute(Request{Command: "configure", Setup: &invalid}); reply.Error == nil {
			t.Fatal("conflicting request displaced the pairing")
		}
		if current := app.snapshot().Setup; current.ID != failed.ID || current.receipt != failed.receipt || cancellations.Load() != 0 {
			t.Fatal("lost cancellation authority after a rejected switch")
		}
	}
	for range 2 {
		if reply := app.execute(Request{Command: "configure", Setup: &switchKey}); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		app.work.Wait()
	}
	if view := app.snapshot().Setup; view.State != "finished" || !view.RelaySaved || !view.RevocationPending || view.Recovery != "" {
		t.Fatal("pending cleanup hid the saved key", view)
	}
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || cancellations.Load() != 1 || saved.PendingFor(relay.URL) != nil || len(saved.Profiles) != 1 ||
		saved.Profiles[0].AccessKey != switchKey.AccessKey || saved.Profiles[0].Role != relayprofile.Service {
		t.Fatal("manual key was not saved exactly once", err, cancellations.Load())
	}
	switchKey.ID = "late"
	if reply := app.execute(Request{Command: "configure", Setup: &switchKey}); reply.Error == nil {
		t.Fatal("a stale switch became an ordinary key import")
	}
}

func TestCancelKeySwitchUsesOriginalAcquisition(t *testing.T) {
	for _, scenario := range []string{"rejected key", "cancel before admission", "resumed elsewhere"} {
		t.Run(scenario, func(t *testing.T) {
			var cancellations atomic.Int32
			relay := relayWithUnconfirmedInstallation(t, &cancellations)
			settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			store := relaysetup.FileStore{Settings: settings}
			app := pairingApp(t, settings, relaysetup.Dependencies{})
			input := SetupInput{ID: "pair", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			submitPairing(t, app, input)
			app.work.Wait()
			// A resumed pairing cannot be cancelled with a receipt reconstructed from its ID.
			input.ID = "resume"
			submitPairing(t, app, input)
			app.work.Wait()
			paused := app.snapshot().Setup
			if paused.Recovery != relaysetup.RecoveryContinue || paused.receipt.ResumeCount != 1 {
				t.Fatal("expected a resumed installation", paused)
			}

			input.ID, input.ReplaceSetupID, input.AccessKey = "switch", paused.ID, "invalid key"
			if scenario == "cancel before admission" {
				run := app.deps.setup
				app.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
					<-ctx.Done()
					return run(ctx, input, progress)
				}
			}
			submitPairing(t, app, input)
			if scenario != "cancel before admission" {
				app.work.Wait()
				if failed := app.snapshot().Setup; failed.Recovery != relaysetup.RecoveryContinue || failed.receipt != paused.receipt || cancellations.Load() != 0 {
					t.Fatal("rejected key should leave the original pairing resumable", failed)
				}
			}
			if scenario == "resumed elsewhere" {
				other := relaysetup.New(relaysetup.Dependencies{Store: store})
				result, err := other.Run(t.Context(), relaysetup.Request{URL: relay.URL, Operation: relaysetup.AddProfile}, nil)
				if err == nil || result.Pairing.OperationID != paused.receipt.OperationID || result.Pairing.ResumeCount != 2 {
					t.Fatal("second client did not resume the installation", err)
				}
			}
			if reply := app.execute(Request{Command: "cancel_setup", SetupID: input.ID}); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			app.work.Wait()
			saved, err := store.Load()
			view := app.snapshot().Setup
			if err != nil || len(saved.Profiles) != 0 || view.State != "failed" || view.Error == nil {
				t.Fatal("cannot report an unconfirmed cancellation as successful", view, err)
			}
			if scenario == "resumed elsewhere" {
				if saved.PendingFor(relay.URL) == nil || cancellations.Load() != 0 || view.Recovery != relaysetup.RecoveryBlocked {
					t.Fatal("stale cancellation did not respect the new acquisition", view)
				}
			} else if saved.PendingFor(relay.URL) != nil || cancellations.Load() != 1 || view.Recovery != relaysetup.RecoveryRevoke {
				t.Fatal("expected local cleanup and a retry for the failed revocation", view, cancellations.Load())
			}
		})
	}
}

func TestNativeRevocationFailureAllowsAnotherRelay(t *testing.T) {
	var cancellations atomic.Int32
	first := relayWithUnconfirmedInstallation(t, &cancellations)
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	setup := newTestNativeSetup(t, store)
	app, _, _ := fixture(t)
	app.deps.setup, app.deps.stopSetup, app.deps.load = setup.run, setup.stop, store.Load
	configure := func(id, url, key string) {
		t.Helper()
		request := Request{Command: "configure", Setup: &SetupInput{ID: id, RelayURL: url, AccessKey: key, RelayOperation: relaysetup.AddProfile}}
		if reply := app.execute(request); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		app.work.Wait()
	}
	configure("setup:1", first.URL, "")
	if view := app.snapshot().Setup; view.Recovery != relaysetup.RecoveryContinue {
		t.Fatalf("missing installation receipt: %+v", view)
	}
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "setup:1"}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "failed" || view.Recovery != relaysetup.RecoveryRevoke || view.Error == nil {
		t.Fatalf("remote failure lost or still blocking: %+v", view)
	}
	configure("setup:2", other.URL, "other-key")
	saved, err := store.Load()
	if err != nil || cancellations.Load() != 1 || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "other-key" {
		t.Fatalf("replacement did not commit independently: %v", err)
	}
}

func TestProxyFailureDuringCancellationRetainsRevocationAndReason(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	address, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The same proxy error permits a key alternative during pairing only.
	network := relaysetup.NewNetwork(&http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
		switch r.URL.Path {
		case "/api/enrollments/installed", "/api/enrollments/cancel":
			return address, nil
		default:
			return nil, nil
		}
	}})
	app := pairingApp(t, store, relaysetup.Dependencies{Network: network})
	submitPairing(t, app, SetupInput{ID: "pair", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile})
	app.work.Wait()
	paused := app.snapshot().Setup
	if paused.Recovery != relaysetup.RecoveryContinue || !paused.SuggestAccessKey || paused.receipt.OperationID == "" {
		t.Fatal("expected an unconfirmed installation with a key alternative", paused)
	}
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: paused.ID}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	view := app.snapshot().Setup
	if view.Recovery != relaysetup.RecoveryRevoke || view.SuggestAccessKey || view.Error == nil ||
		view.Error.Code != "setup_revocation_pending" || view.Error.ConnectionProblem != "proxy_auth" {
		t.Fatal("expected pending revocation with proxy diagnosis and no key alternative", view)
	}
	setup := newTestNativeSetup(t, store)
	if err := setup.stop(t.Context(), paused.receipt, relaysetup.AbandonPairing); !errors.Is(err, relaysetup.ErrRevocationPending) || cancellations.Load() != 1 {
		t.Fatal("original revocation was not available for retry", err)
	}
}

func TestNativeEnrollmentUsesSanitizedHostnameAndFallback(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	setup := newTestNativeSetup(t, store)
	setup.hostname = func() (string, error) { return "  studio\tpc  ", nil }
	if got := setup.defaultDeviceName(); got != "studiopc" {
		t.Fatalf("device name = %q, want %q", got, "studiopc")
	}
	setup.hostname = func() (string, error) { return "", errors.New("unavailable") }
	if got := setup.defaultDeviceName(); got != relaysetup.DefaultDeviceName("") {
		t.Fatalf("fallback device name = %q, want %q", got, relaysetup.DefaultDeviceName(""))
	}
}

func TestNativeRemoveRelayPreferencePersistsCleanConfig(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	initial := relayconfig.Config{
		Profiles: []relayprofile.Candidate{
			{PublicURL: "https://one.example", AccessKey: "one-key"},
			{PublicURL: "https://two.example", AccessKey: "two-key"},
		},
		ActiveRelays: []string{"https://one.example", "https://two.example"},
	}
	if err := store.Replace(initial); err != nil {
		t.Fatal(err)
	}
	result, err := newTestNativeSetup(t, store).run(t.Context(), SetupInput{
		Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: "https://one.example"},
	}, nil)
	if err != nil || result.FrontendSaved || result.RelaySaved || !result.RelayRemoved {
		t.Fatalf("unexpected result=%+v err=%v", result, err)
	}
	missing, err := newTestNativeSetup(t, store).run(t.Context(), SetupInput{
		Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: "https://one.example"},
	}, nil)
	if err == nil || missing.RelayRemoved {
		t.Fatalf("unexpected missing remove result=%+v err=%v", missing, err)
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].PublicURL != "https://two.example" ||
		len(saved.ActiveRelays) != 1 {
		t.Fatalf("unexpected saved config: %+v err=%v", saved, err)
	}
}

type recordingSetupEngine struct {
	startErr error
	notified atomic.Int32
}

func (e *recordingSetupEngine) StartRelaySetup(context.Context, engine.RelaySetupRequest) (*engine.Task[engine.RelaySetupResult], error) {
	return nil, e.startErr
}

func (e *recordingSetupEngine) StopRelaySetupOperation(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
	return nil
}

func (e *recordingSetupEngine) NotifyRelaySettingsChanged(context.Context) { e.notified.Add(1) }

func TestNativeSetupNotifiesEngineAfterSettingsUpdates(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	initial := relayconfig.Config{
		Profiles:     []relayprofile.Candidate{{PublicURL: "https://one.example", AccessKey: "k"}},
		ActiveRelays: []string{"https://one.example"},
	}
	if err := store.Replace(initial); err != nil {
		t.Fatal(err)
	}
	mock := &recordingSetupEngine{startErr: errors.New("relay start failed")}
	setup := newNativeSetup(store, mock)

	// Preference edits notify only when settings.Update commits.
	for _, edit := range []relayconfig.PreferenceEdit{
		{Action: "community_nodes", Value: "off"},
		{Action: "mode", Value: "selected"},
		{Action: "frontend", Value: "https://front.example"},
		{Action: "remove", Value: "https://one.example"},
	} {
		before := mock.notified.Load()
		if _, err := setup.run(t.Context(), SetupInput{Preference: &edit}, nil); err != nil {
			t.Fatalf("preference %+v failed: %v", edit, err)
		}
		if mock.notified.Load() != before+1 {
			t.Fatalf("preference %+v did not notify engine", edit)
		}
	}

	// Failed preference edits must not notify.
	beforeFail := mock.notified.Load()
	if _, err := setup.run(t.Context(), SetupInput{
		Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: "https://missing.example"},
	}, nil); err == nil {
		t.Fatal("expected missing remove error")
	}
	if mock.notified.Load() != beforeFail {
		t.Fatalf("failed preference edit notified engine: before=%d after=%d", beforeFail, mock.notified.Load())
	}

	// Direct FrontURL edit notifies both standalone and when subsequent relay setup fails.
	beforeFrontOnly := mock.notified.Load()
	if result, err := setup.run(t.Context(), SetupInput{FrontURL: "https://front-only.example"}, nil); err != nil || !result.FrontendSaved {
		t.Fatalf("front-only edit = (%+v, %v)", result, err)
	}
	if mock.notified.Load() != beforeFrontOnly+1 {
		t.Fatalf("front-only edit did not notify engine")
	}

	beforeFrontWithFailingRelay := mock.notified.Load()
	result, err := setup.run(t.Context(), SetupInput{
		FrontURL: "https://front-with-relay.example", RelayURL: "https://relay.example", RelayOperation: relaysetup.AddProfile,
	}, nil)
	if !result.FrontendSaved || err == nil {
		t.Fatalf("front+failing relay = (%+v, %v)", result, err)
	}
	if mock.notified.Load() != beforeFrontWithFailingRelay+1 {
		t.Fatalf("committed front_url did not notify engine when relay setup failed")
	}
}
