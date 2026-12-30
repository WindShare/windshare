package desktop

import (
	"context"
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
	a.deps.setup, a.deps.load = setup.run, store.Load
	a.deps.relayRecovery, a.deps.retryRelayRevocations = e.RelayRecovery, e.RetryRelayRevocations
	return a
}

func submitPairing(t *testing.T, a *Application, input SetupInput) {
	t.Helper()
	if reply := a.execute(Request{Command: "configure", Setup: &input}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
}

func TestDesktopReplacesInterruptedAuthorizationAfterRelayRemoval(t *testing.T) {
	var cancellations atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancellations)
	settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	if err := settings.Replace(relayconfig.Config{
		Profiles: []relayprofile.Candidate{{PublicURL: relay.URL, AccessKey: "old-key"}},
	}); err != nil {
		t.Fatal(err)
	}
	app := pairingApp(t, settings, relaysetup.Dependencies{})
	run := func(input SetupInput) SetupView {
		t.Helper()
		submitPairing(t, app, input)
		app.work.Wait()
		return app.snapshot().Setup
	}
	original := run(SetupInput{ID: "reauth", RelayURL: relay.URL, RelayOperation: relaysetup.AuthorizeDevice})
	if original.InterruptedInstallation.Attempt == "" {
		t.Fatal("expected interrupted reauthorization")
	}
	removed := run(SetupInput{ID: "remove", Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: relay.URL}})
	if removed.Removal != relayconfig.RemovedProfile {
		t.Fatal("failed to remove the saved relay")
	}

	input := SetupInput{ID: "add", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile, AccessKey: "manual-key"}
	offer := run(input)
	if offer.InterruptedInstallation.Options != relaysetup.CanReplace || offer.InterruptedInstallation.Attempt == "" || offer.InterruptedInstallation.Attempt == original.InterruptedInstallation.Attempt || cancellations.Load() != 0 {
		t.Fatal("missing a replacement choice for the removed relay")
	}
	input.ID, input.AccessKey = "invalid", "invalid key"
	input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.ReplaceInstallation, Attempt: offer.InterruptedInstallation.Attempt}
	rejected := run(input)
	if rejected.InterruptedInstallation.Attempt != offer.InterruptedInstallation.Attempt || cancellations.Load() != 0 {
		t.Fatal("rejected key lost the replacement choice")
	}

	input.ID, input.AccessKey = "corrected", "manual-key"
	done := run(input)
	saved, err := (relaysetup.FileStore{Settings: settings}).Load()
	if err != nil || !done.RelaySaved || !done.RevocationPending || cancellations.Load() != 1 ||
		saved.HasPendingInstallation(relay.URL) || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != input.AccessKey {
		t.Fatalf("unavailable console prevented manual replacement: %v", err)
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
	if failed := app.snapshot().Setup; failed.State != "failed" || failed.InterruptedInstallation.Attempt == "" {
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
	original := app.snapshot().Setup.InterruptedInstallation.Attempt
	if original == "" {
		t.Fatal("missing initial attempt")
	}

	input.ID = "restart"
	input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.RestartInstallation, Attempt: original}
	submitPairing(t, app, input)
	app.work.Wait()
	replacement := app.snapshot().Setup
	if replacement.State != "failed" || replacement.Error == nil || replacement.Error.Code == "setup_revocation_pending" || !replacement.RevocationPending || replacement.InterruptedInstallation.Attempt == "" || replacement.InterruptedInstallation.Attempt == original || cancellations.Load() != 1 {
		t.Fatalf("lost primary failure or previous cancellation: state=%s error=%v pending=%t received=%d", replacement.State, replacement.Error, replacement.RevocationPending, cancellations.Load())
	}

	input.ID, input.Action = "stale", relaysetup.AbandonInstallation
	submitPairing(t, app, input)
	app.work.Wait()
	if stale := app.snapshot().Setup; stale.Error == nil || stale.Error.Code != "setup_superseded" || cancellations.Load() != 1 {
		t.Fatalf("stale discard affected the replacement: %+v", stale)
	}

	input.ID, input.Attempt = "abandon", replacement.InterruptedInstallation.Attempt
	submitPairing(t, app, input)
	app.work.Wait()
	if discarded := app.snapshot().Setup; discarded.State != "cancelled" || discarded.RelaySaved || discarded.Error != nil || !discarded.RevocationPending || cancellations.Load() != 2 {
		t.Fatalf("remote failure obscured the local discard: %+v", discarded)
	}
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.HasPendingInstallation(relay.URL) {
		t.Fatalf("discard left a resumable key: %v", err)
	}
}

func TestDesktopAbandonmentNeverReportsASavedRelay(t *testing.T) {
	app, _, starts := fixture(t)
	createShareAwaitingNetwork(t, app, createRequest())
	release := make(chan struct{})
	app.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		<-release
		if ctx.Err() != nil {
			t.Error("a second cancel interrupted the discard")
		}
		return SetupResult{RelayURL: input.RelayURL}, nil
	}
	submitPairing(t, app, SetupInput{ID: "discard", RelayURL: "https://private.example", RelayOperation: relaysetup.AddProfile,
		Action: relaysetup.AbandonInstallation, Attempt: "attempt"})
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
	if starts.Load() != 0 {
		t.Fatal("discarding an uninstalled credential resumed a waiting share")
	}
}

func TestSavingRelayDoesNotWaitForOldRevocations(t *testing.T) {
	app, _, _ := fixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	app.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		result := SetupResult{RelayURL: input.RelayURL, RelaySaved: true}
		if input.ID == "first" {
			result.Revocations = relaysetup.RevocationRunning
			input.startRevocations(func(ctx context.Context) relaysetup.RevocationStatus {
				close(started)
				select {
				case <-release:
					return relaysetup.RevocationClear
				case <-ctx.Done():
					return relaysetup.RevocationDeferred
				}
			})
		}
		return result, nil
	}
	submitPairing(t, app, SetupInput{ID: "first", RelayURL: "https://first.example", RelayOperation: relaysetup.AddProfile})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing post-commit revocation")
	}
	if view := waitSnapshotCondition(t, app, func(s Snapshot) bool { return s.Setup.State == "finished" }).Setup; !view.RelaySaved || !view.RevocationPending {
		t.Fatalf("cleanup delayed the committed profile: %+v", view)
	}
	submitPairing(t, app, SetupInput{ID: "second", RelayURL: "https://second.example", RelayOperation: relaysetup.AddProfile})
	close(release)
	app.work.Wait()
	if view := app.snapshot().Setup; view.ID != "second" || view.State != "finished" || view.RevocationPending {
		t.Fatalf("late cleanup changed the new setup: %+v", view)
	}
}
