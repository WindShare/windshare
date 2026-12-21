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
