package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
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
