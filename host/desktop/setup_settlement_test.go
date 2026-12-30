package desktop

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

// Publication reloads preferences after the engine has settled, while the
// client can still see and cancel the running setup.
func cancelBeforePublication(t *testing.T, app *Application, input SetupInput, beforeCancel func()) SetupView {
	t.Helper()
	// A resumed share reloads settings too. Only interrupt publication.
	cancel := sync.OnceFunc(func() {
		if beforeCancel != nil {
			beforeCancel()
		}
		reply := app.execute(Request{Command: "cancel_setup", SetupID: input.ID})
		if reply.Error != nil || reply.Snapshot.Setup.State != "cancelling" {
			t.Errorf("cancel was not accepted before publication: %v", reply.Error)
		}
	})
	load := app.deps.load
	app.deps.load = func() (relayconfig.Config, error) {
		cancel()
		return load()
	}
	submitPairing(t, app, input)
	app.work.Wait()
	app.deps.load = load
	return app.snapshot().Setup
}

func TestLateAbandonmentTargetsOnlyTheInterruptedActivation(t *testing.T) {
	for _, scenario := range []string{"claim", "resume", "remote failure", "takeover", "other claim", "committed"} {
		t.Run(scenario, func(t *testing.T) {
			var cancellations atomic.Int32
			var installed any = "lost acknowledgement"
			status := http.StatusOK
			if scenario == "committed" {
				installed = struct{}{}
			}
			if scenario == "remote failure" {
				status = http.StatusServiceUnavailable
			}
			relay := installationRelay(t, &cancellations, installed, status)
			cfg := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			store := relaysetup.FileStore{Settings: cfg}
			app := pairingApp(t, cfg, relaysetup.Dependencies{})
			input := SetupInput{ID: "setup", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			var preserved string
			if scenario == "resume" || scenario == "other claim" {
				submitPairing(t, app, input)
				app.work.Wait()
				first := app.snapshot().Setup.InterruptedInstallation
				if first.Attempt == "" {
					t.Fatal("missing prior claim")
				}
				input.ID = "retry"
				if scenario == "resume" {
					input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.ResumeInstallation, Attempt: first.Attempt}
				} else {
					// Discovering a pending claim while adding a key gives no ownership.
					input.AccessKey, preserved = "manual-key", first.Attempt
				}
			}
			createShareAwaitingNetwork(t, app, createRequest())
			view := cancelBeforePublication(t, app, input, func() {
				if scenario != "takeover" {
					return
				}
				cli := relaysetup.New(relaysetup.Dependencies{Store: store})
				_, err := cli.Run(t.Context(), relaysetup.Request{URL: relay.URL, Operation: relaysetup.AddProfile}, nil)
				if next, ok := errors.AsType[*relaysetup.InterruptedInstallation](err); ok {
					preserved = next.Attempt
				} else {
					t.Errorf("second client failed to take ownership: %v", err)
				}
			})
			recovery, err := app.deps.relayRecovery()
			if err != nil {
				t.Fatal(err)
			}
			if resumed := app.snapshot().Shares[0].TaskID != ""; resumed != (scenario == "committed") {
				t.Fatalf("share resumed = %t after late cancellation, setup = %s", resumed, view.State)
			}
			switch scenario {
			case "committed":
				saved, err := cfg.Load()
				if err != nil || !view.RelaySaved || view.State != "finished" || len(saved.Profiles) != 1 || cancellations.Load() != 0 {
					t.Fatal("late cancel rolled back the saved relay", err)
				}
			case "takeover", "other claim":
				if len(recovery.Relays) != 1 || recovery.Relays[0].Installation == nil || recovery.Relays[0].Installation.Attempt != preserved || cancellations.Load() != 0 {
					t.Fatal("cancellation touched a different attempt")
				}
				if scenario == "takeover" && (view.Error == nil || view.Error.Code != "setup_superseded") {
					t.Fatal("stale cancellation reported success", view)
				}
			case "remote failure":
				if view.State != "cancelled" || view.Error != nil || !view.RevocationPending || len(recovery.Relays) != 1 ||
					len(recovery.Relays[0].Revocations) != 1 || recovery.Relays[0].Installation != nil || cancellations.Load() != 1 {
					t.Fatal("remote failure must leave only a retryable receipt", view)
				}
			default:
				if view.State != "cancelled" || view.Error != nil || view.RelaySaved || len(recovery.Relays) != 0 || cancellations.Load() != 1 {
					t.Fatalf("abandoned attempt remained recoverable: state=%s cancels=%d err=%v", view.State, cancellations.Load(), view.Error)
				}
			}
		})
	}
}

func TestAbandonBeforeResumeStartsUsesTheDisplayedAttempt(t *testing.T) {
	var cancellations atomic.Int32
	relay := installationRelay(t, &cancellations, "lost acknowledgement", http.StatusOK)
	cfg := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	app := pairingApp(t, cfg, relaysetup.Dependencies{})
	input := SetupInput{ID: "first", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
	submitPairing(t, app, input)
	app.work.Wait()
	input.ID = "resume"
	input.InstallationDecision = relaysetup.InstallationDecision{Action: relaysetup.ResumeInstallation, Attempt: app.snapshot().Setup.InterruptedInstallation.Attempt}
	run := app.deps.setup
	app.deps.setup = func(ctx context.Context, command SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
		if command.Action == relaysetup.ResumeInstallation {
			if reply := app.execute(Request{Command: "cancel_setup", SetupID: command.ID}); reply.Error != nil {
				t.Error(reply.Error)
			}
		}
		return run(ctx, command, report)
	}
	submitPairing(t, app, input)
	app.work.Wait()
	recovery, err := app.deps.relayRecovery()
	if err != nil || app.snapshot().Setup.State != "cancelled" || len(recovery.Relays) != 0 || cancellations.Load() != 1 {
		t.Fatal("abandonment before the ownership handoff lost the displayed attempt", err)
	}
}

func TestLateAbandonmentCannotMaskStorageFailure(t *testing.T) {
	app, _, _ := fixture(t)
	input := SetupInput{ID: "resume", RelayURL: "https://private.example", RelayOperation: relaysetup.AddProfile}
	app.deps.setup = func(ctx context.Context, command SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if command.Action == relaysetup.AbandonInstallation {
			if ctx.Err() != nil || command.Attempt != "owned" {
				t.Error("discard lacked an independent context or the owned attempt")
			}
			return SetupResult{}, relaysetup.ErrCancellationUnconfirmed
		}
		return SetupResult{uncommittedAttempt: "owned"}, errors.New("interrupted")
	}
	if view := cancelBeforePublication(t, app, input, nil); view.Error == nil || view.Error.Code != "setup_cancellation_unconfirmed" {
		t.Fatal("failed local retirement reported success", view)
	}
	input.ID = "unknown"
	app.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
		return SetupResult{}, relayconfig.ErrCommitUnknown
	}
	if view := cancelBeforePublication(t, app, input, nil); view.State != "failed" || view.Error == nil {
		t.Fatal("unknown commit reported cancellation", view)
	}
}
