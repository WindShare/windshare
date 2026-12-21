package desktop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestShareCancellationJoinsSetupAndRetainsRetryableCleanup(t *testing.T) {
	a, _, starts := fixture(t)
	a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
		return nil, engine.ErrNetworkUnavailable
	}
	entered, joined := make(chan struct{}), make(chan struct{})
	a.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
		progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
			VerificationURL: "https://console.example/approve",
			UserCode:        "ABCD-EFGH",
			ServiceLogin:    &relaysetup.ServiceLogin{Status: relaysetup.LoginAvailable, URL: "https://account.example/device#invite=token", Host: "account.example"},
		}})
		close(entered)
		<-ctx.Done()
		close(joined)
		return SetupResult{FrontendSaved: true, RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "enrollment-1"}}, ctx.Err()
	}
	var cancellations atomic.Int32
	a.deps.stopSetup = func(_ context.Context, receipt relaysetup.PairingReceipt, _ relaysetup.StopReason) error {
		select {
		case <-joined:
		default:
			t.Error("enrollment cleanup raced the running setup")
		}
		if receipt.OperationID != "enrollment-1" {
			t.Error("cancellation targeted another relay")
		}
		if cancellations.Add(1) == 1 {
			return errors.New("relay unreachable")
		}
		return nil
	}
	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
	if reply := a.execute(setupRequest()); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	<-entered
	if running := a.snapshot().Setup; running.Step.Approval() == nil || running.Step.Approval().ServiceLogin == nil || running.Step.Approval().VerificationURL == "" || running.Step.Approval().UserCode == "" {
		t.Fatalf("approval state was not populated before cancellation: %+v", running)
	}
	reply := a.execute(Request{Command: "cancel", OperationID: "operation"})
	if reply.Snapshot.Shares[0].State != Finished || reply.Snapshot.Setup.Step.Approval() != nil {
		t.Fatalf("cancellation did not fence admission and approval: %+v", reply.Snapshot.Setup)
	}
	a.work.Wait()
	view := a.snapshot().Setup
	if view.State != "cancel_failed" || !view.FrontendSaved || view.Error == nil || view.Recovery != relaysetup.RecoveryRetryCancel ||
		view.Step.Approval() != nil {
		t.Fatalf("lost cancellation receipt: %+v", view)
	}
	retryReply := a.execute(Request{Command: "cancel_setup", SetupID: view.ID})
	if retryReply.Error != nil {
		t.Fatal(retryReply.Error)
	}
	if retryReply.Snapshot.Setup.State != "cancelling" || retryReply.Snapshot.Setup.Recovery != "" {
		t.Fatalf("cancelling snapshot leaked recovery state: %+v", retryReply.Snapshot.Setup)
	}
	a.work.Wait()
	settled := a.snapshot().Setup
	if settled.State != "cancelled" || settled.Step.Approval() != nil ||
		cancellations.Load() != 2 || starts.Load() != 0 {
		t.Fatalf("retry did not clean up the original setup without admitting a share: %+v", settled)
	}
	a.execute(Request{Command: "cancel_setup", SetupID: view.ID})
	a.work.Wait()
	if cancellations.Load() != 2 {
		t.Fatal("replayed cancellation repeated completed cleanup")
	}
}

func TestShutdownWaitsForEnrollmentCancellation(t *testing.T) {
	a, _, _ := fixture(t)
	entered, cleanup, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		close(entered)
		<-ctx.Done()
		return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "enrollment-1"}}, ctx.Err()
	}
	a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
		close(cleanup)
		<-release
		return nil
	}
	request := setupRequest()
	request.OperationID = ""
	a.execute(request)
	<-entered
	done := make(chan error, 1)
	go func() { done <- a.close().Err }()
	<-cleanup
	select {
	case <-done:
		t.Error("shutdown returned before enrollment cleanup joined")
	default:
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSetupCleanupDoesNotCancelUnacquiredOrCommittedApproval(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt SetupView
	}{
		{name: "restart", receipt: SetupView{State: "failed", RelayURL: "https://relay.example", receipt: relaysetup.PairingReceipt{OperationID: "other"}, Recovery: relaysetup.RecoveryRestart}},
		{name: "blocked", receipt: SetupView{State: "failed", RelayURL: "https://relay.example", receipt: relaysetup.PairingReceipt{OperationID: "other"}, Recovery: relaysetup.RecoveryBlocked}},
		{name: "relay_saved", receipt: SetupView{State: "cancelling", RelayURL: "https://relay.example", receipt: relaysetup.PairingReceipt{OperationID: "settled"}, RelaySaved: true}},
		{name: "empty_relay", receipt: SetupView{State: "cancelling"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			receipt := tc.receipt
			receipt.Step = SetupStep{state: deviceApprovalStep{
				Source: relaysetup.ApprovalNew, VerificationURL: "https://console.example/approve", UserCode: "ABCD-EFGH",
				ServiceLogin: &relaysetup.ServiceLogin{Status: relaysetup.LoginAvailable, URL: "https://account.example/device#invite=token", Host: "account.example"},
			}}
			a.setup = receipt
			a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
				t.Error("cleanup attempted to revoke another workflow's approval")
				return nil
			}
			a.finishSetupStop(receipt.cleanupReceipt(receipt.Recovery), relaysetup.AbandonPairing)
			settled := a.snapshot().Setup
			if settled.State != "cancelled" || settled.Recovery != "" || settled.Step.Approval() != nil {
				t.Fatalf("finished setup did not settle cleanly: %+v", settled)
			}
		})
	}
}

func TestDamagedPairingDoesNotTrapDesktopInCancellation(t *testing.T) {
	a, _, _ := fixture(t)
	a.setup = SetupView{ID: "damaged", State: "cancelling", receipt: relaysetup.PairingReceipt{OperationID: "operation"}}
	a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
		return relaysetup.ErrDamagedSetup
	}
	a.finishSetupStop(a.setup.receipt, relaysetup.AbandonPairing)
	settled := a.snapshot().Setup
	if settled.State != "failed" || settled.Recovery != relaysetup.RecoveryRestart ||
		settled.Error == nil || settled.cleanupReceipt(settled.Recovery).OperationID != "" {
		t.Fatalf("damaged receipt still requires cleanup or appeared cancelled: %+v", settled)
	}
}

func TestStaleSetupCancellationCannotCancelNewSetup(t *testing.T) {
	a, _, _ := fixture(t)
	a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
		return SetupResult{}, nil
	}
	request := setupRequest()
	request.OperationID = ""
	a.execute(request)
	a.work.Wait()
	previous := request.Setup.ID
	request.Setup = &SetupInput{ID: "new-setup", FrontURL: "https://new.example"}
	a.execute(request)
	a.work.Wait()
	if reply := a.execute(Request{Command: "cancel_setup", SetupID: previous}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if view := a.snapshot().Setup; view.ID != request.Setup.ID || view.State != "finished" {
		t.Fatalf("stale cancellation changed another setup: %+v", view)
	}
}

func TestLateSetupCancellationDoesNotCancelResumedShare(t *testing.T) {
	a, _, starts := fixture(t)
	var saved atomic.Bool
	start := a.deps.start
	a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
		if !saved.Load() {
			return nil, engine.ErrNetworkUnavailable
		}
		return start(ctx, request)
	}
	a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
		saved.Store(true)
		return SetupResult{RelayURL: setupRequest().Setup.RelayURL, RelaySaved: true}, nil
	}
	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
	if reply := a.execute(setupRequest()); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	a.work.Wait()
	before := a.snapshot()
	if before.Setup.State != "finished" || starts.Load() != 1 || before.Shares[0].State == Finished {
		t.Fatalf("setup did not finish and resume share: setup=%+v share=%+v starts=%d", before.Setup, before.Shares[0], starts.Load())
	}

	reply := a.execute(Request{Command: "cancel_setup", SetupID: before.Setup.ID})
	if reply.Error != nil {
		t.Fatalf("late cancel_setup failed: %+v", reply.Error)
	}
	if reply.Snapshot.Revision != before.Revision {
		t.Fatalf("late cancel_setup mutated state: before=%d after=%d", before.Revision, reply.Snapshot.Revision)
	}
	after := a.snapshot()
	if after.Setup.State != "finished" || after.Shares[0].State == Finished || after.Shares[0].State == Stopping {
		t.Fatalf("late cancel_setup cancelled resumed share: setup=%+v share=%+v", after.Setup, after.Shares[0])
	}
}

func TestShareScopedSetupCancellationPreservesBlockedShareForRetry(t *testing.T) {
	a, _, starts := fixture(t)
	var saved atomic.Bool
	start := a.deps.start
	a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
		if !saved.Load() {
			return nil, engine.ErrNetworkUnavailable
		}
		return start(ctx, request)
	}
	entered := make(chan struct{})
	var cleanedUp atomic.Int32
	a.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if input.ID == "setup:1" {
			close(entered)
			<-ctx.Done()
			return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "enrollment-1"}}, ctx.Err()
		}
		saved.Store(true)
		return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
	}
	a.deps.stopSetup = func(_ context.Context, receipt relaysetup.PairingReceipt, _ relaysetup.StopReason) error {
		if receipt.OperationID != "enrollment-1" {
			t.Errorf("unexpected cleanup operation: %q", receipt.OperationID)
		}
		cleanedUp.Add(1)
		return nil
	}

	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
	first := setupRequest()
	if reply := a.execute(first); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	<-entered

	if reply := a.execute(Request{Command: "cancel_setup", SetupID: first.Setup.ID}); reply.Error != nil {
		t.Fatalf("cancel_setup failed: %+v", reply.Error)
	}
	a.work.Wait()

	afterCancel := a.snapshot()
	if afterCancel.Setup.State != "cancelled" || cleanedUp.Load() != 1 || starts.Load() != 0 {
		t.Fatalf("setup cancellation did not settle cleanly: setup=%+v cleanedUp=%d starts=%d", afterCancel.Setup, cleanedUp.Load(), starts.Load())
	}
	if afterCancel.Shares[0].State != AwaitingNetwork {
		t.Fatalf("cancel_setup terminated blocked share: share=%+v", afterCancel.Shares[0])
	}

	retry := setupRequest()
	retry.Setup.ID = "setup:2"
	retry.Setup.RelayURL = "https://replacement.example"
	if reply := a.execute(retry); reply.Error != nil {
		t.Fatalf("retry configure after setup cancellation rejected: %+v", reply.Error)
	}
	admitted(t, a)
	a.work.Wait()
	if a.snapshot().Setup.State != "finished" || starts.Load() != 1 {
		t.Fatalf("retry configure did not resume preserved share: setup=%+v starts=%d", a.snapshot().Setup, starts.Load())
	}
}

func TestConfigureRejectsEndedRunningShare(t *testing.T) {
	a, task, _ := fixture(t)
	a.execute(createRequest())
	admitted(t, a)
	task.StopShare()
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == Stopping })

	if reply := a.execute(setupRequest()); reply.Error == nil || reply.Error.Message != "creation operation has finished" {
		t.Fatalf("expected stopping operation rejection, got: %+v", reply.Error)
	}

	task.finish()
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == Finished })

	reply := a.execute(setupRequest())
	if reply.Error == nil || reply.Error.Message != "creation operation has finished" {
		t.Fatalf("expected finished operation rejection, got: %+v", reply.Error)
	}
}

func TestCancelledSetupWithoutRelayReceiptSkipsCleanupAndOmitsRecovery(t *testing.T) {
	a, _, _ := fixture(t)
	entered := make(chan struct{})
	a.deps.setup = func(ctx context.Context, _ SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		close(entered)
		<-ctx.Done()
		return SetupResult{}, ctx.Err()
	}
	a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
		t.Error("cleanup attempted to cancel without a relay receipt")
		return nil
	}
	request := setupRequest()
	request.OperationID = ""
	if reply := a.execute(request); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	<-entered
	cancelReply := a.execute(Request{Command: "cancel_setup", SetupID: request.Setup.ID})
	if cancelReply.Error != nil {
		t.Fatal(cancelReply.Error)
	}
	if cancelReply.Snapshot.Setup.State != "cancelling" || cancelReply.Snapshot.Setup.Recovery != "" {
		t.Fatalf("cancelling snapshot leaked recovery: %+v", cancelReply.Snapshot.Setup)
	}
	a.work.Wait()
	settled := a.snapshot().Setup
	if settled.State != "cancelled" || settled.Recovery != "" {
		t.Fatalf("cancelled setup did not settle cleanly: %+v", settled)
	}
}

func TestGuestOptInRacePreservesCommittedOwnerAndNormalGuestSwitchStillWorks(t *testing.T) {
	t.Run("owner_approval_wins_race", func(t *testing.T) {
		a, _, starts := fixture(t)
		var saved atomic.Bool
		start := a.deps.start
		a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
			if !saved.Load() {
				return nil, engine.ErrNetworkUnavailable
			}
			return start(ctx, request)
		}
		var setupCalls atomic.Int32
		var racePending atomic.Bool
		var supersededLogged atomic.Bool
		a.deps.log = func(event string, fields any) {
			if event == "host.setup_guest_superseded" {
				if payload, ok := fields.(map[string]any); ok && payload["relay_origin"] == "https://chosen.example" {
					supersededLogged.Store(true)
				}
			}
		}
		a.deps.setup = func(_ context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			setupCalls.Add(1)
			if input.Anonymous {
				t.Error("guest retry overwrote committed owner credential")
			}
			progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
				GuestAvailable:  true,
				VerificationURL: "https://console.example/approve",
				UserCode:        "ABCD-EFGH",
			}})
			saved.Store(true)
			racePending.Store(true)
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
		}
		a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
			t.Error("cleanup should not run when owner approval already committed")
			return nil
		}
		a.deps.load = func() (relayconfig.Config, error) {
			// Simulate clicking "Connect as guest" right after owner enrollment
			// commits on disk, before runSetup acquires a.mu.
			if racePending.CompareAndSwap(true, false) {
				if reply := a.execute(Request{Command: "guest_setup", SetupID: "setup:1"}); reply.Error != nil {
					t.Errorf("guest_setup rejected during race window: %+v", reply.Error)
				}
			}
			return configured(), nil
		}

		a.execute(createRequest())
		awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
		if reply := a.execute(setupRequest()); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		admitted(t, a)
		a.work.Wait()

		view := a.snapshot().Setup
		if view.State != "finished" || !view.RelaySaved || view.Error != nil || setupCalls.Load() != 1 || starts.Load() != 1 || !supersededLogged.Load() {
			t.Fatalf("owner race did not finish cleanly: setup=%+v calls=%d starts=%d logged=%v", view, setupCalls.Load(), starts.Load(), supersededLogged.Load())
		}
	})

	t.Run("guest_opt_in_interrupts_pending_approval", func(t *testing.T) {
		a, _, starts := fixture(t)
		var saved atomic.Bool
		start := a.deps.start
		a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
			if !saved.Load() {
				return nil, engine.ErrNetworkUnavailable
			}
			return start(ctx, request)
		}
		approvalReady := make(chan struct{})
		var anonymousSeen atomic.Bool
		a.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			if !input.Anonymous {
				progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
					GuestAvailable:  true,
					VerificationURL: "https://console.example/approve",
					UserCode:        "ABCD-EFGH",
				}})
				close(approvalReady)
				<-ctx.Done()
				return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "enrollment-1"}}, ctx.Err()
			}
			if input.FrontURL != "" {
				t.Errorf("guest retry re-sent front_url: %q", input.FrontURL)
			}
			anonymousSeen.Store(true)
			saved.Store(true)
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
		}

		a.execute(createRequest())
		awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
		if reply := a.execute(setupRequest()); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		<-approvalReady
		if reply := a.execute(Request{Command: "guest_setup", SetupID: "setup:1"}); reply.Error != nil {
			t.Fatalf("guest_setup failed: %+v", reply.Error)
		}
		admitted(t, a)
		a.work.Wait()

		view := a.snapshot().Setup
		if view.State != "finished" || !view.RelaySaved || !anonymousSeen.Load() || starts.Load() != 1 {
			t.Fatalf("guest opt-in did not complete cleanly: setup=%+v anon=%v starts=%d", view, anonymousSeen.Load(), starts.Load())
		}
	})

	t.Run("explicit_cancel_after_guest_request_still_cancels", func(t *testing.T) {
		a, _, starts := fixture(t)
		a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
			return nil, engine.ErrNetworkUnavailable
		}
		var racePending atomic.Bool
		a.deps.setup = func(_ context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
				GuestAvailable:  true,
				VerificationURL: "https://console.example/approve",
				UserCode:        "ABCD-EFGH",
			}})
			racePending.Store(true)
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
		}
		a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
			t.Error("cleanup should not revoke a committed relay")
			return nil
		}
		a.deps.load = func() (relayconfig.Config, error) {
			if racePending.CompareAndSwap(true, false) {
				if reply := a.execute(Request{Command: "guest_setup", SetupID: "setup:1"}); reply.Error != nil {
					t.Errorf("guest_setup failed: %+v", reply.Error)
				}
				if reply := a.execute(Request{Command: "cancel_setup", SetupID: "setup:1"}); reply.Error != nil {
					t.Errorf("cancel_setup failed: %+v", reply.Error)
				}
			}
			return configured(), nil
		}

		a.execute(createRequest())
		awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
		if reply := a.execute(setupRequest()); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		a.work.Wait()

		view := a.snapshot().Setup
		if view.State != "cancelled" || starts.Load() != 0 {
			t.Fatalf("explicit cancel after guest_setup did not cancel without admitting: setup=%+v starts=%d", view, starts.Load())
		}
	})
}

func TestGuestSetupIdempotencyAndGuardrails(t *testing.T) {
	t.Run("duplicate_and_replayed_requests_are_idempotent", func(t *testing.T) {
		a, _, _ := fixture(t)
		approvalReady, guestStarted, releaseGuest := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseOwner := make(chan struct{})
		var emitStaleProgress func(relaysetup.Progress)
		var anonymousCalls atomic.Int32
		a.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			if !input.Anonymous {
				emitStaleProgress = progress
				progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
					GuestAvailable:  true,
					VerificationURL: "https://console.example/approve",
					UserCode:        "ABCD-EFGH",
				}})
				close(approvalReady)
				<-ctx.Done()
				<-releaseOwner
				return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "enrollment-1"}}, ctx.Err()
			}
			anonymousCalls.Add(1)
			close(guestStarted)
			<-releaseGuest
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
		}

		req := setupRequest()
		req.OperationID = ""
		if reply := a.execute(req); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		<-approvalReady

		if reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID}); reply.Error != nil {
			t.Fatalf("first guest_setup failed: %+v", reply.Error)
		}
		// Stale progress emitted while unwinding owner approval must not re-expose approval state.
		emitStaleProgress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
			GuestAvailable:  true,
			VerificationURL: "https://console.example/approve",
			UserCode:        "ABCD-EFGH",
		}})
		if view := a.snapshot().Setup; view.Step.Approval() != nil {
			t.Fatalf("stale progress restored approval after guest_setup: %+v", view)
		}
		// Replay/double-click while guestRequested is set must succeed idempotently.
		if reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID}); reply.Error != nil {
			t.Fatalf("duplicate guest_setup during guestRequested failed: %+v", reply.Error)
		}

		close(releaseOwner)
		<-guestStarted
		// Replay while anonymous stage is running must also succeed idempotently.
		if reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID}); reply.Error != nil {
			t.Fatalf("replayed guest_setup during guest stage failed: %+v", reply.Error)
		}

		close(releaseGuest)
		a.work.Wait()
		before := a.snapshot()
		if before.Setup.State != "finished" || anonymousCalls.Load() != 1 {
			t.Fatalf("guest setup did not finish once: setup=%+v calls=%d", before.Setup, anonymousCalls.Load())
		}
		// Late replay after completion must be a no-op with unchanged revision.
		reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID})
		if reply.Error != nil || reply.Snapshot.Revision != before.Revision {
			t.Fatalf("late guest_setup after finish mutated or failed: reply=%+v before_rev=%d", reply, before.Revision)
		}
		// Superseded setup ID must remain idempotent once a newer setup starts.
		next := setupRequest()
		next.OperationID = ""
		next.Setup.ID = "setup:2"
		a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
			return SetupResult{RelayURL: next.Setup.RelayURL, RelaySaved: true}, nil
		}
		if reply := a.execute(next); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		a.work.Wait()
		if reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID}); reply.Error != nil {
			t.Fatalf("stale guest_setup for superseded setup failed: %+v", reply.Error)
		}
	})

	t.Run("late_guest_after_owner_finish_and_non_guest_guardrails", func(t *testing.T) {
		a, _, _ := fixture(t)
		// Empty or unknown setup IDs must still be rejected.
		for _, id := range []string{"", "unknown-setup"} {
			if reply := a.execute(Request{Command: "guest_setup", SetupID: id}); reply.Error == nil {
				t.Fatalf("expected rejection for setup_id=%q", id)
			}
		}

		entered, release := make(chan struct{}), make(chan struct{})
		a.deps.setup = func(_ context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
			progress(relaysetup.Progress{Stage: "approval_required", Approval: &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew,
				GuestAvailable:  false,
				VerificationURL: "https://console.example/approve",
				UserCode:        "PRIV-CODE",
			}})
			close(entered)
			<-release
			return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
		}
		req := setupRequest()
		req.OperationID = ""
		if reply := a.execute(req); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		<-entered
		// Private relay approval (GuestAvailable == false) must reject guest_setup while running.
		if reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID}); reply.Error == nil {
			t.Fatal("private relay accepted guest_setup while running")
		}
		close(release)
		a.work.Wait()
		// Once owner approval already finished the setup, a racing late click is a no-op.
		before := a.snapshot()
		reply := a.execute(Request{Command: "guest_setup", SetupID: req.Setup.ID})
		if reply.Error != nil || reply.Snapshot.Revision != before.Revision || a.snapshot().Setup.State != "finished" {
			t.Fatalf("late guest_setup after owner finish failed: reply=%+v before_rev=%d", reply, before.Revision)
		}
	})
}
