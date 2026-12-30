package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestNetworkRetryRetainsSelectionAndUsesCurrentOwnerBackoff(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry", true: "cancel"}[cancelled], func(t *testing.T) {
			a, _, starts := fixture(t)
			start := a.deps.start
			next := &engine.NetworkUnavailableError{Reason: engine.NetworkDirectoryUnavailable, RetryAt: time.Now().Add(time.Hour)}
			a.deps.load = func() (relayconfig.Config, error) { return relayconfig.Config{}, nil }
			var attempts atomic.Int32
			a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
				attempts.Add(1)
				if next != nil {
					return nil, next
				}
				return start(ctx, request)
			}
			a.execute(createRequest())
			view := awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
			a.work.Wait()
			if view.Blocking == nil || view.Blocking.Recovery != RetryCreation || view.Blocking.RetryAtMS != next.RetryAt.UnixMilli() || a.snapshot().active() {
				t.Fatalf("waiting contract: %+v", view)
			}
			next = &engine.NetworkUnavailableError{Reason: next.Reason, RetryAt: next.RetryAt.Add(time.Minute)}
			reply := a.execute(Request{Command: "resume", OperationID: "operation"})
			if reply.Error != nil {
				t.Fatal(reply.Error)
			}
			view = awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
			a.work.Wait()
			if view.Blocking.RetryAtMS != next.RetryAt.UnixMilli() || attempts.Load() != 2 || starts.Load() != 0 {
				t.Fatal("retry did not query the current owner decision", view)
			}
			if cancelled {
				a.execute(Request{Command: "cancel", OperationID: "operation"})
			}
			next = nil
			a.execute(Request{Command: "resume", OperationID: "operation"})
			a.work.Wait()
			if cancelled {
				if starts.Load() != 0 || a.snapshot().Shares[0].Result.Outcome != OutcomeCancelled {
					t.Fatal("retry resurrected cancelled selection")
				}
			} else {
				if starts.Load() != 1 || admitted(t, a).OperationID != "operation" || len(a.operations["operation"].paths) != 1 {
					t.Fatal("retry lost selection or operation identity")
				}
			}
		})
	}
}

func TestNetworkRetryLoadsNewExplicitSettingsDuringDirectoryCooldown(t *testing.T) {
	a, _, starts := fixture(t)
	config := relayconfig.Config{}
	a.deps.load = func() (relayconfig.Config, error) { return config, nil }
	start := a.deps.start
	cooldown := &engine.NetworkUnavailableError{Reason: engine.NetworkDirectoryUnavailable, RetryAt: time.Now().Add(time.Hour)}
	a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
		candidates := request.RelayIntent.Candidates()
		if len(candidates) == 0 {
			return nil, cooldown
		}
		if len(candidates) != 1 || candidates[0].PublicURL != configured().SelectionOrder[0] || request.Frontend != configured().FrontURL {
			t.Error("retry lost the newly saved selection")
		}
		return start(ctx, request)
	}
	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
	a.work.Wait()
	config = configured()
	a.execute(Request{Command: "resume", OperationID: "operation"})
	admitted(t, a)
	if starts.Load() != 1 {
		t.Fatal("directory cooldown blocked an available configured relay")
	}
}

func TestPersistentNetworkReasonsRequireExplicitRecovery(t *testing.T) {
	for _, test := range []struct {
		reason   engine.NetworkBlockingReason
		recovery RecoveryAction
	}{
		{engine.NetworkUnprovisioned, ConfigureCreation},
		{engine.NetworkInvalidConfiguration, ReplaceBuild},
		{engine.NetworkTrustStateUnreadable, RepairTrustState},
		{engine.NetworkTrustStateInvalid, RepairTrustState},
		{engine.NetworkTrustStateUnwritable, RepairTrustState},
	} {
		t.Run(string(test.reason), func(t *testing.T) {
			a, _, _ := fixture(t)
			a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
				return nil, &engine.NetworkUnavailableError{Reason: test.reason, Cause: errors.New("diagnostic")}
			}
			a.execute(createRequest())
			view := awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingConfiguration })
			if view.Blocking.Reason != CreationBlockingReason(test.reason) || view.Blocking.Recovery != test.recovery || view.Blocking.RetryAtMS != 0 {
				t.Fatalf("%+v", view.Blocking)
			}
		})
	}
}

func TestSetupDoesNotRequireBlockedCreation(t *testing.T) {
	for _, withShare := range []bool{false, true} {
		t.Run(map[bool]string{false: "settings", true: "running_share"}[withShare], func(t *testing.T) {
			a, _, starts := fixture(t)
			request := setupRequest()
			request.OperationID = ""
			if withShare {
				a.execute(createRequest())
				admitted(t, a)
				request.OperationID = "operation"
			}
			var saves atomic.Int32
			a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
				saves.Add(1)
				return SetupResult{}, nil
			}
			if reply := a.execute(request); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			a.work.Wait()
			a.execute(request)
			expectedStarts := int32(0)
			if withShare {
				expectedStarts = 1
			}
			if saves.Load() != 1 || starts.Load() != expectedStarts || a.snapshot().Setup.State != "finished" {
				t.Fatal("setup replay changed existing shares")
			}
		})
	}
}

func TestMissingDefaultSettingsStillAdmitDefaultShare(t *testing.T) {
	previous, explicit := os.LookupEnv(relayconfig.ConfigFileEnvironment)
	_ = os.Unsetenv(relayconfig.ConfigFileEnvironment)
	t.Cleanup(func() {
		if explicit {
			_ = os.Setenv(relayconfig.ConfigFileEnvironment, previous)
		}
	})
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	path, err := relayconfig.Path()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("fixture settings exist", err)
	}
	a, _, starts := fixture(t)
	a.deps.load = relayconfig.Load
	a.execute(createRequest())
	admitted(t, a)
	if starts.Load() != 1 {
		t.Fatal("default settings required setup")
	}

	t.Setenv(relayconfig.ConfigFileEnvironment, filepath.Join(t.TempDir(), "explicit-missing.json"))
	config, err := relayconfig.Load()
	if !errors.Is(err, os.ErrNotExist) || config.FrontURL != "" {
		t.Fatal("explicit missing settings were ignored", err)
	}
}

func TestRelayReviewRetainsShareUntilSavedSelectionIsConfirmed(t *testing.T) {
	const raw = "https://own.example/é%2Fx?route=private-route"
	config, err := relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"` + raw + `","access_key":"private-key"}],
		"active_relays":["` + raw + `"],"configured_relays_only":true}`))
	if err != nil {
		t.Fatal(err)
	}
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	if err := store.Replace(config); err != nil {
		t.Fatal(err)
	}
	setup := newTestNativeSetup(t, store)
	app, _, starts := fixture(t)
	app.deps.load, app.deps.setup = store.Load, setup.run
	app.execute(createRequest())
	blocked := awaitShare(t, app, "operation", func(s Share) bool { return s.State == AwaitingConfiguration })
	if starts.Load() != 0 || blocked.Blocking == nil || blocked.Blocking.Reason != blockingRelayReviewRequired ||
		blocked.Blocking.Recovery != ConfigureCreation || blocked.Error == nil || strings.Contains(blocked.Error.Message, "private-") {
		t.Fatal("expected an actionable relay review before starting the engine")
	}
	reply := app.execute(Request{
		Command: "configure", OperationID: "operation",
		Setup: &SetupInput{ID: "confirm", Preference: &relayconfig.PreferenceEdit{
			Action: "confirm-previous", Value: config.MountRepairs()[0].Reference,
		}},
	})
	if reply.Error != nil {
		t.Fatal(reply.Error)
	}
	admitted(t, app)
	if starts.Load() != 1 {
		t.Fatal("confirming the original address should resume the same share once")
	}
}

func TestFrontendAdmissionGuardsUnconfiguredBuildsAndBackupFallback(t *testing.T) {
	// 1. Unprovisioned build with explicit relay and no frontend blocks before starting engine,
	//    then automatically resumes once a receiver website is saved.
	a, _, starts := fixture(t)
	a.deps.defaultFrontend = ""
	currentConfig := relayconfig.Config{
		SelectionOrder: []string{"https://relay.example"},
		Profiles:       []relayprofile.Candidate{{PublicURL: "https://relay.example"}},
	}
	a.deps.load = func() (relayconfig.Config, error) { return currentConfig, nil }
	a.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if input.Preference == nil || input.Preference.Action != "frontend" {
			t.Fatalf("unexpected setup input: %+v", input)
		}
		currentConfig.FrontURL = input.Preference.Value
		return SetupResult{FrontendSaved: true}, nil
	}
	a.execute(createRequest())
	blocked := awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingConfiguration })
	a.work.Wait()
	if starts.Load() != 0 || blocked.Blocking == nil ||
		blocked.Blocking.Reason != blockingFrontendRequired ||
		blocked.Blocking.Recovery != ConfigureCreation ||
		blocked.Error == nil || blocked.Error.Code != string(blockingFrontendRequired) ||
		blocked.Error.EngineCode != "" {
		t.Fatalf("missing frontend block = %+v (error=%+v, starts=%d)", blocked, blocked.Error, starts.Load())
	}
	reply := a.execute(Request{
		Command:     "configure",
		OperationID: "operation",
		Setup: &SetupInput{
			ID:         "setup:frontend",
			Preference: &relayconfig.PreferenceEdit{Action: "frontend", Value: "https://receiver.example"},
		},
	})
	if reply.Error != nil {
		t.Fatal(reply.Error)
	}
	admitted(t, a)
	if starts.Load() != 1 {
		t.Fatalf("saving frontend did not resume blocked share: starts=%d", starts.Load())
	}

	// 2. Fresh unprovisioned build without relays surfaces network unprovisioned before frontend.
	unprovisioned, _, unprovisionedStarts := fixture(t)
	unprovisioned.deps.defaultFrontend = ""
	unprovisioned.deps.load = func() (relayconfig.Config, error) { return relayconfig.Config{}, nil }
	unprovisioned.deps.networkUnavailability = func() *engine.NetworkUnavailableError {
		return &engine.NetworkUnavailableError{Reason: engine.NetworkUnprovisioned}
	}
	unprovisioned.execute(createRequest())
	unprovisionedView := awaitShare(t, unprovisioned, "operation", func(s Share) bool { return s.State == AwaitingConfiguration })
	if unprovisionedStarts.Load() != 0 || unprovisionedView.Blocking == nil ||
		unprovisionedView.Blocking.Reason != CreationBlockingReason(engine.NetworkUnprovisioned) {
		t.Fatalf("unprovisioned priority = %+v (starts=%d)", unprovisionedView, unprovisionedStarts.Load())
	}

	// 3. Invalid explicit front_url blocks with frontend_required rather than relay configuration.
	invalidFront, _, invalidStarts := fixture(t)
	invalidFront.deps.load = func() (relayconfig.Config, error) {
		cfg := configured()
		cfg.FrontURL = "wss://invalid.example"
		return cfg, nil
	}
	invalidFront.execute(createRequest())
	invalidView := awaitShare(t, invalidFront, "operation", func(s Share) bool { return s.State == AwaitingConfiguration })
	if invalidStarts.Load() != 0 || invalidView.Blocking == nil ||
		invalidView.Blocking.Reason != blockingFrontendRequired {
		t.Fatalf("invalid frontend block = %+v (starts=%d)", invalidView, invalidStarts.Load())
	}

	// 4. Backup-only built-in manifest resolves its backup entry as default frontend.
	backupDefault := defaultBuiltInFrontend(&networkconfig.Config{BackupEntry: "https://backup.example"})
	if backupDefault != "https://backup.example" {
		t.Fatalf("backup-only built-in frontend = %q", backupDefault)
	}
	if got := defaultBuiltInFrontend(&networkconfig.Config{LinkHost: "https://primary.example", BackupEntry: "https://backup.example"}); got != "https://primary.example" {
		t.Fatalf("primary built-in frontend = %q", got)
	}
	if got := defaultBuiltInFrontend(nil); got != "" {
		t.Fatalf("nil network frontend = %q", got)
	}
	backupApp, _, backupStarts := fixture(t)
	backupApp.deps.defaultFrontend = backupDefault
	backupApp.deps.load = func() (relayconfig.Config, error) { return relayconfig.Config{}, nil }
	backupApp.execute(createRequest())
	admitted(t, backupApp)
	if backupStarts.Load() != 1 {
		t.Fatalf("backup-only default frontend did not admit share: starts=%d", backupStarts.Load())
	}
}

func TestRetainFailedSelectionIgnoresCleanupOnlyNetworkFailure(t *testing.T) {
	a, _, _ := fixture(t)
	cleanupErr := errors.New("relay deregistration timed out")
	op := &operation{
		id:        "op:cleanup-only",
		createdAt: time.Now(),
		paths:     []string{"file.txt"},
		phase: running{
			selectedRelays: true,
			task: &fakeShare{
				id: "engine:cleanup-only",
				state: engine.ShareSnapshot{
					State:        engine.TaskFinished,
					Startup:      engine.ShareStartupFailed,
					StartupError: context.Canceled,
					Result: &engine.TaskResult[engine.ShareResult]{
						Outcome:      engine.OutcomeFailed,
						FailureClass: engine.FailureNetwork,
						CleanupError: cleanupErr,
						CleanupClass: engine.FailureNetwork,
						StopReason:   engine.Cancelled,
					},
				},
			},
		},
	}
	a.mu.Lock()
	view := a.reconcileAndProjectLocked(op)
	phase := op.phase
	a.mu.Unlock()
	if _, waiting := phase.(awaitingNetwork); waiting {
		t.Fatalf("cleanup-only network failure entered awaitingNetwork: view=%+v", view)
	}
	if view.State != Finished || view.Error == nil || view.Error.Code != "share_failed" ||
		view.Error.Message != cleanupErr.Error() ||
		view.Result == nil || view.Result.Error != "" || view.Result.CleanupError != cleanupErr.Error() {
		t.Fatalf("cleanup-only share view = %+v (result=%+v, error=%+v)", view, view.Result, view.Error)
	}
}
