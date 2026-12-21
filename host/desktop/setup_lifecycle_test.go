package desktop

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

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
	a.deps.setup, a.deps.load = setup.run, store.Load
	return a
}

func submitPairing(t *testing.T, a *Application, input SetupInput) {
	t.Helper()
	if reply := a.execute(Request{Command: "configure", Setup: &input}); reply.Error != nil {
		t.Fatal(reply.Error)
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
	if failed := app.snapshot().Setup; failed.State != "failed" || failed.InterruptedInstallation == "" {
		t.Fatal("expected interrupted installation")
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
	if !view.RelaySaved || !view.RevocationPending || cancellations.Load() != 1 {
		t.Fatal("manual setup must succeed even if revocation fails", view)
	}
	saved, err := store.Load()
	if err != nil || saved.FrontURL != imported.FrontURL || len(saved.Profiles) != 2 || saved.Profiles[1].AccessKey != input.AccessKey {
		t.Fatal("manual setup displaced the import", err)
	}
}

func TestDesktopKeepsRevocationWarningAlongsideInterruptedReplacement(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	app := pairingApp(t, store, relaysetup.Dependencies{})
	input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
	submitPairing(t, app, input)
	app.work.Wait()
	original := app.snapshot().Setup.InterruptedInstallation
	if original == "" {
		t.Fatal("missing initial attempt")
	}

	input.ID = "restart"
	input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.RestartInstallation, Attempt: original}
	submitPairing(t, app, input)
	app.work.Wait()
	replacement := app.snapshot().Setup
	if replacement.State != "failed" || replacement.Error == nil || replacement.Error.Code == "setup_revocation_pending" || !replacement.RevocationPending || replacement.InterruptedInstallation == "" || replacement.InterruptedInstallation == original || cancellations.Load() != 1 {
		t.Fatalf("lost primary failure or previous cancellation: %+v", replacement)
	}

	input.ID, input.Action = "stale", relaysetup.AbandonInstallation
	submitPairing(t, app, input)
	app.work.Wait()
	if stale := app.snapshot().Setup; stale.Error == nil || stale.Error.Code != "setup_superseded" || cancellations.Load() != 1 {
		t.Fatalf("stale discard affected the replacement: %+v", stale)
	}

	input.ID, input.Attempt = "abandon", replacement.InterruptedInstallation
	submitPairing(t, app, input)
	app.work.Wait()
	if discarded := app.snapshot().Setup; discarded.RelaySaved || discarded.Error == nil || discarded.Error.Code != "setup_revocation_pending" || cancellations.Load() != 2 {
		t.Fatalf("missing remote failure after discard: %+v", discarded)
	}
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.HasPendingInstallation(relay.URL) {
		t.Fatalf("discard left a resumable key: %v", err)
	}
}

func TestDesktopAbandonmentNeverReportsASavedRelay(t *testing.T) {
	app, _, _ := fixture(t)
	release := make(chan struct{})
	app.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		<-release
		if ctx.Err() != nil {
			t.Error("a second cancel interrupted the discard")
		}
		return SetupResult{RelayURL: input.RelayURL}, nil
	}
	submitPairing(t, app, SetupInput{ID: "discard", RelayURL: "https://private.example", RelayOperation: relaysetup.AddProfile,
		InstallationDecision: relaysetup.InstallationDecision{Action: relaysetup.AbandonInstallation, Attempt: "attempt"}})
	if view := app.snapshot().Setup; view.State != "cancelling" || view.Step.Kind() != "" {
		t.Errorf("discard offered another action: %+v", view)
	}
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "discard"}); reply.Error != nil {
		t.Error(reply.Error)
	}
	close(release)
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "cancelled" || view.RelaySaved || view.Error != nil {
		t.Fatalf("unexpected discard result: %+v", view)
	}
}
