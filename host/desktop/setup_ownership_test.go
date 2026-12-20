package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func blockedPairingShare(t *testing.T, app *Application, id string) {
	t.Helper()
	app.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
		return nil, engine.ErrNetworkUnavailable
	}
	request := createRequest()
	request.OperationID = id
	if r := app.execute(request); r.Error != nil {
		t.Fatal(r.Error)
	}
	awaitShare(t, app, id, func(s Share) bool { return s.State == AwaitingNetwork })
}

func pairingRequest(id, shareID, url, key string) Request {
	return Request{Command: "configure", OperationID: shareID, Setup: &SetupInput{
		ID: id, RelayURL: url, RelayOperation: relaysetup.AddProfile, AccessKey: key,
	}}
}

func TestShareCancellationFollowsPairingsAcrossForms(t *testing.T) {
	const share = "original"
	for _, scenario := range []string{"two paused", "B installed", "key offer", "settings origin", "settings takeover", "other share", "own retry", "failed switch after retry", "intervening client"} {
		t.Run(scenario, func(t *testing.T) {
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			var first, second atomic.Int32
			a := relayWithUnconfirmedInstallation(t, &first)
			b := relayWithUnconfirmedInstallation(t, &second)
			app := pairingApp(t, store, relaysetup.Dependencies{})
			blockedPairingShare(t, app, share)
			submit := func(req Request) SetupView {
				t.Helper()
				if r := app.execute(req); r.Error != nil {
					t.Fatal(r.Error)
				}
				app.work.Wait()
				return app.snapshot().Setup
			}
			origin := share
			if scenario == "settings origin" {
				origin = ""
			}
			paused := submit(pairingRequest("first", origin, a.URL, ""))
			if paused.Recovery != relaysetup.RecoveryContinue || paused.receipt.OperationID == "" {
				t.Fatal("A did not pause", paused)
			}
			var wantA, wantB int32 = 1, 0
			switch scenario {
			case "two paused":
				if submit(pairingRequest("second", share, b.URL, "")).Recovery != relaysetup.RecoveryContinue {
					t.Fatal("B did not pause")
				}
				wantB = 1
			case "B installed":
				if !submit(pairingRequest("second", share, b.URL, "saved-key")).RelaySaved {
					t.Fatal("B did not commit")
				}
			case "key offer":
				offer := submit(pairingRequest("offer", "", a.URL, "manual-key"))
				if offer.Recovery != relaysetup.RecoveryReplace || offer.replacement.Target() != paused.receipt {
					t.Fatal("missing key replacement offer")
				}
			default:
				next := share
				wantResumes := uint64(1)
				switch scenario {
				case "settings takeover":
					next = ""
				case "intervening client":
					client := relaysetup.New(relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}})
					result, err := client.Run(t.Context(), relaysetup.Request{URL: a.URL, Operation: relaysetup.AddProfile}, nil)
					if err == nil || result.Pairing.OperationID != paused.receipt.OperationID {
						t.Fatal("second client did not acquire the interrupted installation")
					}
					wantResumes++
				case "other share":
					next = "other"
					blockedPairingShare(t, app, next)
				}
				if scenario != "own retry" && scenario != "failed switch after retry" {
					wantA = 0
				}
				retry := submit(pairingRequest("retry", next, a.URL+"/", ""))
				if retry.receipt.OperationID != paused.receipt.OperationID || retry.receipt.ResumeCount != wantResumes {
					t.Fatal("retry did not acquire the original enrollment", retry)
				}
				if scenario == "failed switch after retry" {
					change := pairingRequest("switch", next, retry.RelayURL, "invalid key")
					change.Setup.ReplaceSetupID = retry.ID
					if rejected := submit(change); rejected.receipt != retry.receipt || rejected.Recovery != relaysetup.RecoveryContinue {
						t.Fatal("key rejection lost the share's acquisition", rejected)
					}
				}
			}
			for range 2 {
				submit(Request{Command: "cancel", OperationID: share})
			}
			if scenario == "other share" && app.snapshot().Setup.State != "failed" {
				t.Fatal("cancelling the old share displaced another share's recovery")
			}
			check := func() {
				t.Helper()
				saved, err := (relaysetup.FileStore{Settings: store}).Load()
				if err != nil || (saved.PendingFor(a.URL) != nil) != (wantA == 0) || saved.PendingFor(b.URL) != nil ||
					first.Load() != wantA || second.Load() != wantB {
					t.Fatalf("unexpected pending records or revocations A=%d B=%d err=%v", first.Load(), second.Load(), err)
				}
				if scenario == "B installed" && (len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "saved-key") {
					t.Fatal("share cancellation discarded the installed relay")
				}
			}
			check()
			if err := app.close().Err; err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func TestCancellingShareDuringRetrySettlesLatestAcquisition(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	var cancels atomic.Int32
	relay := relayWithUnconfirmedInstallation(t, &cancels)
	app := pairingApp(t, store, relaysetup.Dependencies{})
	blockedPairingShare(t, app, "share")
	if r := app.execute(pairingRequest("first", "share", relay.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	run := app.deps.setup
	acquired := make(chan struct{})
	app.deps.setup = func(ctx context.Context, input SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
		result, err := run(ctx, input, report)
		close(acquired)
		<-ctx.Done()
		return result, err
	}
	if r := app.execute(pairingRequest("retry", "share", relay.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	select {
	case <-acquired:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not return its receipt")
	}
	app.execute(Request{Command: "cancel", OperationID: "share"})
	app.work.Wait()
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || cancels.Load() != 1 || saved.PendingFor(relay.URL) != nil {
		t.Fatal("cancellation did not settle the resumed pairing exactly once", err)
	}
}

func TestParkedCleanupCannotOverwriteAnotherFormOrLoseLocalFailure(t *testing.T) {
	app, _, _ := fixture(t)
	blockedPairingShare(t, app, "share")
	app.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if input.RelayURL == "" {
			return SetupResult{FrontendSaved: true}, nil
		}
		return SetupResult{receipt: relaysetup.PairingReceipt{OperationID: "pending"}, RelayURL: input.RelayURL}, errors.New("offline")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	app.deps.stopSetup = func(_ context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
		if receipt.OperationID != "pending" || reason != relaysetup.AbandonPairing {
			t.Error("lost abandonment intent", receipt, reason)
		}
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return errors.New("local store unavailable")
		}
		return nil
	}
	if r := app.execute(pairingRequest("A", "share", "https://relay.example", "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	submitPairing(t, app, SetupInput{ID: "frontend", FrontURL: "https://new.example"})
	app.work.Wait()
	app.execute(Request{Command: "cancel", OperationID: "share"})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("share cancellation skipped parked cleanup")
	}
	replay := app.execute(Request{Command: "cancel", OperationID: "share"})
	other := app.execute(Request{Command: "configure", Setup: &SetupInput{ID: "new", FrontURL: "https://other.example"}})
	close(release)
	app.work.Wait()
	if replay.Error != nil || other.Error != nil || app.snapshot().Setup.ID != "new" || !app.snapshot().Setup.FrontendSaved || calls.Load() != 1 {
		t.Fatal("old cleanup blocked or overwrote the current setup")
	}
	if err := app.close().Err; err != nil || calls.Load() != 2 {
		t.Fatal("failed local cleanup was not retried on shutdown", err)
	}
}

func TestStoppedShareClearsPausedSetupProjectionWhilePreservingPairing(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	var cancels atomic.Int32
	relayA := relayWithUnconfirmedInstallation(t, &cancels)
	app := pairingApp(t, store, relaysetup.Dependencies{})
	blockedPairingShare(t, app, "share:1")

	if r := app.execute(pairingRequest("pause-a", "share:1", relayA.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	paused := app.snapshot().Setup
	if paused.State != "failed" || paused.Recovery != relaysetup.RecoveryContinue || paused.OperationID != "share:1" {
		t.Fatalf("expected paused share setup, got %+v", paused)
	}

	task := &fakeShare{
		id:      "engine:stopped",
		state:   engine.ShareSnapshot{State: engine.TaskRunning},
		events:  make(chan engine.Observation, 1),
		changed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	prevClose := app.deps.close
	app.deps.close = func(ctx context.Context) error {
		task.finish()
		return prevClose(ctx)
	}
	app.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) { return task, nil }
	if r := app.execute(Request{Command: "resume", OperationID: "share:1"}); r.Error != nil {
		t.Fatal(r.Error)
	}
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Preparing })
	if got := app.snapshot().Setup; got.State != "failed" || got.OperationID != "share:1" {
		t.Fatalf("preparing share cleared paused setup before link was ready: %+v", got)
	}
	task.mu.Lock()
	task.state.Ready.Frontend = "https://front.example"
	task.mu.Unlock()
	task.ready()
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Sharing })
	if got := app.snapshot().Setup; got.State != "idle" {
		t.Fatalf("sharing share kept stale paused setup projection: %+v", got)
	}

	stopReply := app.execute(Request{Command: "stop", TaskID: string(task.ID())})
	if stopReply.Error != nil {
		t.Fatal(stopReply.Error)
	}
	if stopReply.Snapshot == nil || stopReply.Snapshot.Setup.State != "idle" {
		t.Fatalf("stopping share kept stale paused setup projection: %+v", stopReply.Snapshot)
	}
	task.finish()
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Finished })
	if got := app.snapshot().Setup; got.State != "idle" {
		t.Fatalf("finished share kept paused setup projection: %+v", got)
	}

	// Disk checkpoint and session pairing ownership remain intact so Settings can resume directly.
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.PendingFor(relayA.URL) == nil || saved.PendingFor(relayA.URL).OperationID != paused.receipt.OperationID {
		t.Fatalf("stopping share discarded on-disk pairing: err=%v pending=%+v", err, saved.PendingFor(relayA.URL))
	}
	if r := app.execute(pairingRequest("resume-a", "", relayA.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	resumed := app.snapshot().Setup
	if resumed.receipt.OperationID != paused.receipt.OperationID || resumed.receipt.ResumeCount != 1 {
		t.Fatalf("resuming after stopped share did not reuse pairing: %+v", resumed)
	}
	if err := app.close().Err; err != nil || cancels.Load() != 0 {
		t.Fatalf("shutdown revoked preserved claimed pairing: err=%v cancels=%d", err, cancels.Load())
	}
}

func TestSwitchRelayToSharingClearsPausedSetupWhilePreservingPairing(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
	const relayB = "https://relay-b.example"
	if err := store.Replace(relayconfig.Config{
		FrontURL:     "https://front.example",
		Profiles:     []relayprofile.Candidate{{PublicURL: relayB, AccessKey: "saved-b"}},
		ActiveRelays: []string{relayB},
	}); err != nil {
		t.Fatal(err)
	}
	var cancels atomic.Int32
	relayA := relayWithUnconfirmedInstallation(t, &cancels)
	app := pairingApp(t, store, relaysetup.Dependencies{})

	original := &fakeShare{
		id:      "engine:auth",
		state:   engine.ShareSnapshot{State: engine.TaskRunning, Startup: engine.ShareAwaitingAuthorization, Authorization: &engine.ShareAuthorization{Kind: engine.ShareOfficialAuthorization}},
		events:  make(chan engine.Observation, 1),
		changed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	switched := &fakeShare{
		id:      "engine:switched",
		state:   engine.ShareSnapshot{State: engine.TaskRunning},
		events:  make(chan engine.Observation, 1),
		changed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	prevClose := app.deps.close
	app.deps.close = func(ctx context.Context) error {
		original.finish()
		switched.finish()
		return prevClose(ctx)
	}
	var starts atomic.Int32
	app.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
		if starts.Add(1) == 1 {
			return original, nil
		}
		return switched, nil
	}

	req := createRequest()
	req.OperationID = "share:1"
	if r := app.execute(req); r.Error != nil {
		t.Fatal(r.Error)
	}
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == AwaitingAuthorization })

	if r := app.execute(pairingRequest("pause-a", "share:1", relayA.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	paused := app.snapshot().Setup
	if paused.State != "failed" || paused.Recovery != relaysetup.RecoveryContinue || paused.OperationID != "share:1" {
		t.Fatalf("expected paused share setup, got %+v", paused)
	}

	if r := app.execute(Request{Command: "switch_relay", OperationID: "share:1", RelayURL: relayB}); r.Error != nil {
		t.Fatal(r.Error)
	}
	original.finish()
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Preparing && s.TaskID == string(switched.ID()) })
	if got := app.snapshot().Setup; got.State != "failed" || got.OperationID != "share:1" {
		t.Fatalf("preparing switched share cleared paused setup too early: %+v", got)
	}

	switched.mu.Lock()
	switched.state.Ready.Frontend = "https://front.example"
	switched.mu.Unlock()
	switched.ready()
	awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Sharing })
	if got := app.snapshot().Setup; got.State != "idle" {
		t.Fatalf("switched share in Sharing kept stale paused setup projection: %+v", got)
	}

	// On-disk checkpoint stays intact so Settings can resume relay A directly.
	saved, err := (relaysetup.FileStore{Settings: store}).Load()
	if err != nil || saved.PendingFor(relayA.URL) == nil || saved.PendingFor(relayA.URL).OperationID != paused.receipt.OperationID {
		t.Fatalf("entering Sharing discarded on-disk pairing: err=%v pending=%+v", err, saved.PendingFor(relayA.URL))
	}
	if r := app.execute(pairingRequest("resume-a", "", relayA.URL, "")); r.Error != nil {
		t.Fatal(r.Error)
	}
	app.work.Wait()
	resumed := app.snapshot().Setup
	if resumed.receipt.OperationID != paused.receipt.OperationID || resumed.receipt.ResumeCount != 1 {
		t.Fatalf("resuming after switched share did not reuse pairing: %+v", resumed)
	}
	if err := app.close().Err; err != nil || cancels.Load() != 0 {
		t.Fatalf("shutdown revoked preserved claimed pairing: err=%v cancels=%d", err, cancels.Load())
	}
}

func TestEndedSharePreservesNonPausedSetupStatesAndOtherScopes(t *testing.T) {
	t.Run("cancel_revocation_pending_preserved", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share:1")
		app.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
			return SetupResult{receipt: relaysetup.PairingReceipt{OperationID: "pending"}, RelayURL: input.RelayURL}, errors.New("offline")
		}
		app.deps.stopSetup = func(_ context.Context, _ relaysetup.PairingReceipt, _ relaysetup.StopReason) error {
			return relaysetup.ErrRevocationPending
		}
		if r := app.execute(pairingRequest("pause", "share:1", "https://relay.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		if r := app.execute(Request{Command: "cancel", OperationID: "share:1"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		got := app.snapshot().Setup
		if got.State != "failed" || got.Recovery != relaysetup.RecoveryRevoke {
			t.Fatalf("ended share wiped revocation-pending outcome: %+v", got)
		}
	})

	t.Run("cancel_settled_preserved", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share:1")
		app.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
			return SetupResult{receipt: relaysetup.PairingReceipt{OperationID: "pending"}, RelayURL: input.RelayURL}, errors.New("offline")
		}
		if r := app.execute(pairingRequest("pause", "share:1", "https://relay.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		if r := app.execute(Request{Command: "cancel", OperationID: "share:1"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		if got := app.snapshot().Setup; got.State != "cancelled" {
			t.Fatalf("ended share wiped cancelled outcome: %+v", got)
		}
	})

	t.Run("global_and_other_share_paused_setups_preserved", func(t *testing.T) {
		for _, owner := range []string{"", "share:2"} {
			app, task, _ := fixture(t)
			if owner != "" {
				blockedPairingShare(t, app, owner)
			}
			app.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) { return task, nil }
			app.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
				return SetupResult{receipt: relaysetup.PairingReceipt{OperationID: "pending"}, RelayURL: input.RelayURL}, errors.New("offline")
			}
			if r := app.execute(pairingRequest("pause", owner, "https://relay.example", "")); r.Error != nil {
				t.Fatal(r.Error)
			}
			app.work.Wait()
			req := createRequest()
			req.OperationID = "share:1"
			if r := app.execute(req); r.Error != nil {
				t.Fatal(r.Error)
			}
			awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Preparing })
			task.ready()
			awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Sharing })
			if got := app.snapshot().Setup; got.State != "failed" || got.OperationID != owner {
				t.Fatalf("unrelated share entering Sharing cleared owner=%q setup: %+v", owner, got)
			}
			if r := app.execute(Request{Command: "stop", TaskID: string(task.ID())}); r.Error != nil {
				t.Fatal(r.Error)
			}
			task.finish()
			awaitShare(t, app, "share:1", func(s Share) bool { return s.State == Finished })
			if got := app.snapshot().Setup; got.State != "failed" || got.OperationID != owner {
				t.Fatalf("stopping unrelated share cleared owner=%q setup: %+v", owner, got)
			}
		}
	})
}

func TestGuestSetupSessionPairingLifecycle(t *testing.T) {
	t.Run("clears_superseded_pairing_after_guest_save", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share:1")
		approvalReady := make(chan struct{})
		app.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			switch {
			case input.ID == "park-other":
				return SetupResult{receipt: relaysetup.PairingReceipt{OperationID: "other-enrollment"}, RelayURL: input.RelayURL}, errors.New("offline")
			case !input.Anonymous:
				progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{
					Source: relaysetup.ApprovalNew, GuestAvailable: true,
					VerificationURL: "https://console.example/approve", UserCode: "ABCD-EFGH",
				}})
				close(approvalReady)
				<-ctx.Done()
				return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "guest-replaced"}}, ctx.Err()
			default:
				if input.replacement != (relaysetup.KeyReplacement{}) {
					t.Errorf("guest retry populated KeyReplacement: %+v", input.replacement)
				}
				return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
			}
		}
		var stoppedMu sync.Mutex
		var stopped []string
		app.deps.stopSetup = func(_ context.Context, receipt relaysetup.PairingReceipt, _ relaysetup.StopReason) error {
			stoppedMu.Lock()
			stopped = append(stopped, receipt.OperationID)
			stoppedMu.Unlock()
			return nil
		}

		if r := app.execute(pairingRequest("park-other", "share:1", "https://other.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()

		if r := app.execute(pairingRequest("guest-flow", "share:1", "https://open.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		<-approvalReady
		if r := app.execute(Request{Command: "guest_setup", SetupID: "guest-flow"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()

		if view := app.snapshot().Setup; view.State != "finished" || !view.RelaySaved {
			t.Fatalf("guest setup did not finish cleanly: %+v", view)
		}
		app.mu.Lock()
		_, guestResidual := app.pairings["guest-replaced"]
		_, otherKept := app.pairings["other-enrollment"]
		app.mu.Unlock()
		if guestResidual || !otherKept {
			t.Fatalf("unexpected session pairings after guest save: guestResidual=%v otherKept=%v", guestResidual, otherKept)
		}

		if r := app.execute(Request{Command: "cancel", OperationID: "share:1"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		if err := app.close().Err; err != nil {
			t.Fatal(err)
		}
		if len(stopped) != 1 || stopped[0] != "other-enrollment" {
			t.Fatalf("expected cleanup only for unrelated pairing, got %v", stopped)
		}
	})

	t.Run("retains_pairing_when_guest_save_fails", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share:1")
		approvalReady := make(chan struct{})
		app.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			if !input.Anonymous {
				progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{
					Source: relaysetup.ApprovalNew, GuestAvailable: true,
					VerificationURL: "https://console.example/approve", UserCode: "ABCD-EFGH",
				}})
				close(approvalReady)
				<-ctx.Done()
				return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "guest-unsettled"}}, ctx.Err()
			}
			return SetupResult{}, errors.New("store unavailable")
		}
		var stopped []relaysetup.PairingReceipt
		var reasons []relaysetup.StopReason
		app.deps.stopSetup = func(_ context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
			stopped = append(stopped, receipt)
			reasons = append(reasons, reason)
			return nil
		}

		if r := app.execute(pairingRequest("guest-fail", "share:1", "https://open.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		<-approvalReady
		if r := app.execute(Request{Command: "guest_setup", SetupID: "guest-fail"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()

		if view := app.snapshot().Setup; view.State != "failed" {
			t.Fatalf("expected failed guest setup, got %+v", view)
		}
		if err := app.close().Err; err != nil {
			t.Fatal(err)
		}
		if len(stopped) != 1 || stopped[0].OperationID != "guest-unsettled" || reasons[0] != relaysetup.ApplicationShutdown {
			t.Fatalf("shutdown lost cleanup for unsettled guest pairing: stopped=%+v reasons=%v", stopped, reasons)
		}
	})
}

func TestUnknownRecoveryIsNotPausedAndRetainsAcquiredPairing(t *testing.T) {
	t.Run("corrupt_config_failure_is_not_paused_pairing", func(t *testing.T) {
		store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
		if err := os.WriteFile(store.Path, []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		app := pairingApp(t, store, relaysetup.Dependencies{})
		request := createRequest()
		request.OperationID = "share:1"
		if r := app.execute(request); r.Error != nil {
			t.Fatal(r.Error)
		}
		awaitShare(t, app, "share:1", func(s Share) bool { return s.State == AwaitingConfiguration })
		if r := app.execute(pairingRequest("broken-load", "share:1", "https://relay.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		view := app.snapshot().Setup
		if view.State != "failed" || view.Recovery != relaysetup.RecoveryUnknown || view.pausedPairing() ||
			view.receipt.OperationID != "" || view.Error == nil || view.Error.ConfigFailure == nil {
			t.Fatalf("unexpected setup view for corrupt config: %+v", view)
		}
		// Sharing or ending the owning share must not treat RecoveryUnknown as a paused pairing to wipe to idle.
		app.mu.Lock()
		app.clearShareSetupProjectionLocked("share:1", Sharing)
		app.clearShareSetupProjectionLocked("share:1", Finished)
		app.mu.Unlock()
		if after := app.snapshot().Setup; after.State != "failed" || after.Recovery != relaysetup.RecoveryUnknown {
			t.Fatalf("clearShareSetupProjectionLocked cleared RecoveryUnknown as a paused pairing: %+v", after)
		}
	})

	t.Run("storage_failure_during_key_switch_keeps_acquired_pairing_for_share_cancel", func(t *testing.T) {
		store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
		var cancels atomic.Int32
		relay := relayWithUnconfirmedInstallation(t, &cancels)
		app := pairingApp(t, store, relaysetup.Dependencies{})
		blockedPairingShare(t, app, "share:1")

		if r := app.execute(pairingRequest("pause", "share:1", relay.URL, "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		paused := app.snapshot().Setup
		if paused.Recovery != relaysetup.RecoveryContinue || paused.receipt.OperationID == "" {
			t.Fatalf("expected paused pairing, got %+v", paused)
		}

		// Simulate a transient storage failure during explicit key replacement.
		if err := os.WriteFile(store.Path, []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		req := pairingRequest("switch", "share:1", paused.RelayURL, "manual-key")
		req.Setup.ReplaceSetupID = paused.ID
		if r := app.execute(req); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		failed := app.snapshot().Setup
		if failed.State != "failed" || failed.Recovery != relaysetup.RecoveryUnknown ||
			failed.pausedPairing() || failed.receipt != paused.receipt {
			t.Fatalf("unexpected failed switch view: %+v", failed)
		}

		// Once storage recovers, cancelling the owning share must still clean up the retained pairing.
		if err := os.Remove(store.Path); err != nil {
			t.Fatal(err)
		}
		if r := app.execute(Request{Command: "cancel", OperationID: "share:1"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		saved, err := (relaysetup.FileStore{Settings: store}).Load()
		if err != nil || saved.PendingFor(relay.URL) != nil || cancels.Load() != 1 {
			t.Fatalf("share cancellation lost acquired pairing after RecoveryUnknown: pending=%+v cancels=%d err=%v",
				saved.PendingFor(relay.URL), cancels.Load(), err)
		}
	})
}

func TestShutdownReleasesParkedSetupsConcurrentlyWithIndependentTimeouts(t *testing.T) {
	app, _, _ := fixture(t)
	app.mu.Lock()
	app.pairings["parked-a"] = sessionPairing{
		receipt: relaysetup.PairingReceipt{OperationID: "parked-a"},
		onExit:  relaysetup.AbandonPairing,
	}
	app.pairings["parked-b"] = sessionPairing{
		receipt: relaysetup.PairingReceipt{OperationID: "parked-b"},
		onExit:  relaysetup.ApplicationShutdown,
	}
	app.mu.Unlock()

	enteredA, enteredB := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	contexts := make(map[string]context.Context, 2)
	reasons := make(map[string]relaysetup.StopReason, 2)
	var releaseFailed atomic.Int32
	app.deps.log = func(event string, _ any) {
		if event == "host.setup_release_failed" {
			releaseFailed.Add(1)
		}
	}
	app.deps.stopSetup = func(ctx context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Errorf("missing shutdown cleanup deadline for %s", receipt.OperationID)
		} else if remaining := time.Until(deadline); remaining > shutdownReleaseTimeout+time.Second {
			t.Errorf("shutdown cleanup deadline for %s exceeded short budget: %v", receipt.OperationID, remaining)
		}
		mu.Lock()
		contexts[receipt.OperationID] = ctx
		reasons[receipt.OperationID] = reason
		mu.Unlock()

		var peer <-chan struct{}
		switch receipt.OperationID {
		case "parked-a":
			close(enteredA)
			peer = enteredB
		case "parked-b":
			close(enteredB)
			peer = enteredA
		default:
			t.Errorf("unexpected parked pairing %q", receipt.OperationID)
			return nil
		}
		select {
		case <-peer:
		case <-time.After(2 * time.Second):
			t.Errorf("parked setup %s did not run concurrently with sibling", receipt.OperationID)
		}
		if receipt.OperationID == "parked-a" {
			return errors.New("console unreachable")
		}
		return nil
	}

	if err := app.close().Err; err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}
	if contexts["parked-a"] == nil || contexts["parked-b"] == nil || contexts["parked-a"] == contexts["parked-b"] {
		t.Fatalf("parked setups did not receive independent timeout contexts: %+v", contexts)
	}
	if reasons["parked-a"] != relaysetup.AbandonPairing || reasons["parked-b"] != relaysetup.ApplicationShutdown {
		t.Fatalf("unexpected stop reasons: %+v", reasons)
	}
	if releaseFailed.Load() != 1 || app.pairings != nil {
		t.Fatalf("unexpected failure log count=%d or residual pairings=%+v", releaseFailed.Load(), app.pairings)
	}
}

func TestParkedRevocationDoesNotBlockShutdown(t *testing.T) {
	t.Run("aborts_blocked_remote_cancel_and_keeps_revocation_receipt", func(t *testing.T) {
		var blockCancel atomic.Bool
		blockCancel.Store(true)
		var cancelEntered sync.Once
		entered := make(chan struct{})
		testDone := make(chan struct{})
		var completedCancels atomic.Int32
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				reply = "unexpected response"
			case "/api/enrollments/cancel":
				if blockCancel.Load() {
					cancelEntered.Do(func() { close(entered) })
					select {
					case <-r.Context().Done():
					case <-testDone:
					}
					return
				}
				completedCancels.Add(1)
				reply = struct{}{}
			default:
				t.Errorf("unexpected setup endpoint %s", r.URL.Path)
				return
			}
			_ = json.NewEncoder(w).Encode(reply)
		}))
		defer relay.Close()
		defer close(testDone)

		store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
		app := pairingApp(t, store, relaysetup.Dependencies{})
		blockedPairingShare(t, app, "share")

		if r := app.execute(pairingRequest("pause", "share", relay.URL, "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.work.Wait()
		paused := app.snapshot().Setup
		if paused.Recovery != relaysetup.RecoveryContinue || paused.receipt.OperationID == "" {
			t.Fatalf("expected paused installing pairing, got %+v", paused)
		}

		// Displace the visible setup so the share-owned pairing is parked.
		submitPairing(t, app, SetupInput{ID: "frontend", FrontURL: "https://front.example"})
		app.work.Wait()

		if r := app.execute(Request{Command: "cancel", OperationID: "share"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("parked revocation did not reach remote /cancel")
		}

		closed := make(chan CloseResult, 1)
		go func() { closed <- app.close() }()
		select {
		case result := <-closed:
			if result.Err != nil {
				t.Fatalf("unexpected close error: %v", result.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("app.close() blocked on unreachable parked revocation")
		}

		// Local pairing is gone while the durable revocation receipt remains retryable.
		setupStore := relaysetup.FileStore{Settings: store}
		saved, err := setupStore.Load()
		if err != nil || saved.PendingFor(relay.URL) != nil {
			t.Fatalf("expected on-disk pairing removed, pending=%+v err=%v", saved.PendingFor(relay.URL), err)
		}
		blockCancel.Store(false)
		restarted := relaysetup.New(relaysetup.Dependencies{Store: setupStore})
		if err := restarted.Cancel(t.Context(), relay.URL); err != nil || completedCancels.Load() != 1 {
			t.Fatalf("preserved revocation receipt did not settle on retry: err=%v cancels=%d", err, completedCancels.Load())
		}
	})

	t.Run("defers_to_release_when_shutdown_already_underway", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share")
		app.mu.Lock()
		app.pairings["parked-1"] = sessionPairing{
			receipt: relaysetup.PairingReceipt{OperationID: "parked-1"},
			shareID: "share",
			onExit:  relaysetup.ApplicationShutdown,
		}
		app.mu.Unlock()

		entered, release := make(chan struct{}), make(chan struct{})
		app.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
			close(entered)
			<-release
			return SetupResult{RelayURL: input.RelayURL}, ctx.Err()
		}
		var parkedLogs atomic.Int32
		app.deps.log = func(event string, _ any) {
			if event == "host.parked_pairing_cleanup" {
				parkedLogs.Add(1)
			}
		}
		var mu sync.Mutex
		var stopped []relaysetup.StopReason
		app.deps.stopSetup = func(ctx context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
			if receipt.OperationID != "parked-1" {
				t.Errorf("unexpected receipt %+v", receipt)
				return nil
			}
			if ctx.Err() != nil {
				t.Errorf("shutdown release received canceled context: %v", ctx.Err())
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > shutdownReleaseTimeout+time.Second {
				t.Errorf("shutdown release missing short deadline: ok=%v", ok)
			}
			mu.Lock()
			stopped = append(stopped, reason)
			mu.Unlock()
			return nil
		}

		if r := app.execute(pairingRequest("active", "share", "https://other.example", "")); r.Error != nil {
			t.Fatal(r.Error)
		}
		<-entered
		if r := app.execute(Request{Command: "cancel", OperationID: "share"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		app.beginShutdown()
		close(release)
		if err := app.close().Err; err != nil {
			t.Fatalf("unexpected close error: %v", err)
		}
		if len(stopped) != 1 || stopped[0] != relaysetup.AbandonPairing || parkedLogs.Load() != 0 {
			t.Fatalf("unexpected deferred parked release: stopped=%v parkedLogs=%d", stopped, parkedLogs.Load())
		}
	})

	t.Run("requeues_for_shutdown_release_if_canceled_before_local_commit", func(t *testing.T) {
		app, _, _ := fixture(t)
		blockedPairingShare(t, app, "share")
		app.mu.Lock()
		app.pairings["parked-race"] = sessionPairing{
			receipt: relaysetup.PairingReceipt{OperationID: "parked-race"},
			shareID: "share",
			onExit:  relaysetup.ApplicationShutdown,
		}
		app.mu.Unlock()

		entered := make(chan struct{})
		var calls atomic.Int32
		var fallbackReason relaysetup.StopReason
		app.deps.stopSetup = func(ctx context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
			if receipt.OperationID != "parked-race" {
				t.Errorf("unexpected receipt %+v", receipt)
				return nil
			}
			if calls.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}
			if ctx.Err() != nil {
				t.Errorf("fallback release received canceled context: %v", ctx.Err())
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > shutdownReleaseTimeout+time.Second {
				t.Errorf("fallback release missing short deadline: ok=%v", ok)
			}
			fallbackReason = reason
			return nil
		}

		if r := app.execute(Request{Command: "cancel", OperationID: "share"}); r.Error != nil {
			t.Fatal(r.Error)
		}
		<-entered
		if err := app.close().Err; err != nil {
			t.Fatalf("unexpected close error: %v", err)
		}
		if calls.Load() != 2 || fallbackReason != relaysetup.AbandonPairing {
			t.Fatalf("pre-commit cancellation did not fall back to shutdown release: calls=%d reason=%q", calls.Load(), fallbackReason)
		}
	})
}
