package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func setupRequest() Request {
	return Request{Command: "configure", OperationID: "operation", Setup: &SetupInput{ID: "setup:1", RelayURL: "https://chosen.example", RelayOperation: relaysetup.AddProfile, FrontURL: "https://front.example"}}
}

func TestSetupResumesOnlyWaitingIntentAndPreservesExplicitChoice(t *testing.T) {
	const explicitRelay = "https://chosen.example?route=one"
	for _, test := range []struct {
		name          string
		setupRelay    string
		cancelled     bool
		wantAdmission bool
	}{
		{name: "same route", setupRelay: "wss://CHOSEN.EXAMPLE:443/?route=one", wantAdmission: true},
		{name: "different route", setupRelay: "https://chosen.example?route=two"},
		{name: "cancelled", setupRelay: explicitRelay, cancelled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, _, starts := fixture(t)
			var saved atomic.Bool
			a.deps.load = func() (relayconfig.Config, error) {
				if saved.Load() {
					return configured(), nil
				}
				return relayconfig.Config{}, nil
			}
			entered, release := make(chan struct{}), make(chan struct{})
			released := sync.OnceFunc(func() { close(release) })
			defer released()
			a.deps.setup = func(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
				close(entered)
				<-release
				saved.Store(true)
				return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
			}
			start := a.deps.start
			a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
				if !saved.Load() {
					return nil, engine.ErrNetworkUnavailable
				}
				if candidates := request.RelayIntent.Candidates(); len(candidates) != 1 || candidates[0].PublicURL != explicitRelay {
					t.Error("explicit relay lost")
				}
				return start(ctx, request)
			}
			create := createRequest()
			create.Relays = []string{explicitRelay}
			a.execute(create)
			awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
			setup := setupRequest()
			setup.Setup.RelayURL = test.setupRelay
			if reply := a.execute(setup); reply.Error != nil {
				t.Fatal(reply.Error)
			}
			<-entered
			if reply := a.execute(setup); reply.Error != nil {
				t.Fatal("setup replay was rejected")
			}
			if test.cancelled {
				a.execute(Request{Command: "cancel", OperationID: "operation"})
			}
			released()
			a.work.Wait()
			if !saved.Load() {
				t.Fatal("share cancellation discarded saved settings")
			}
			view := a.snapshot().Shares[0]
			switch {
			case test.cancelled:
				if starts.Load() != 0 || view.Result == nil || view.Result.Outcome != OutcomeCancelled {
					t.Fatal("late setup resurrected share")
				}
			case test.wantAdmission:
				if starts.Load() != 1 || view.OperationID != create.OperationID || view.TaskID == "" {
					t.Fatal("setup did not resume the original share")
				}
			default:
				if starts.Load() != 0 || view.State != AwaitingNetwork {
					t.Fatal("saving a different route restarted an explicit share")
				}
			}
		})
	}
}

func TestCancellationDuringAdmissionRemainsQueryableAndCancelsLateTask(t *testing.T) {
	a, task, starts := fixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	start := a.deps.start
	a.deps.start = func(ctx context.Context, request engine.ShareRequest) (shareTask, error) {
		close(entered)
		<-release
		return start(ctx, request)
	}
	a.execute(createRequest())
	<-entered
	reply := a.execute(Request{Command: "cancel", OperationID: "operation"})
	if reply.Snapshot.Shares[0].State != Stopping {
		t.Fatal("admission blocks cancellation or hides joined ownership")
	}
	if a.execute(Request{Command: "list"}).Error != nil {
		t.Fatal("admission blocks queries")
	}
	close(release)
	a.work.Wait()
	if starts.Load() != 1 || task.Snapshot().State != engine.TaskStopping {
		t.Fatal("late task escaped cancellation")
	}
}

func TestShutdownWithdrawsLateAdmissionBeforeEngineClose(t *testing.T) {
	a, task, _ := fixture(t)
	entered := make(chan struct{})
	a.deps.start = func(ctx context.Context, _ engine.ShareRequest) (shareTask, error) {
		close(entered)
		// A concurrent engine start may still return a handle after cancellation.
		<-ctx.Done()
		return task, nil
	}
	a.execute(createRequest())
	<-entered
	a.beginShutdown()
	a.work.Wait()
	if task.Snapshot().State != engine.TaskStopping {
		t.Fatal("late share survived shutdown until engine close")
	}
	if err := a.close().Err; err != nil {
		t.Fatal(err)
	}
	if reason := task.Snapshot().Result.StopReason; reason != engine.ApplicationClosed {
		t.Fatalf("late share stopped with reason %v", reason)
	}
}

func TestShutdownWithdrawsLiveSharesBeforeRevokingEnrollment(t *testing.T) {
	a, task, _ := fixture(t)
	entered := make(chan struct{})
	a.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		close(entered)
		<-ctx.Done()
		return SetupResult{RelayURL: input.RelayURL, receipt: relaysetup.PairingReceipt{OperationID: "pending"}}, ctx.Err()
	}
	var revoked bool
	a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
		revoked = true
		// An unreachable relay can consume the whole cleanup budget here.
		if task.Snapshot().State != engine.TaskStopping {
			t.Error("active share was still serving during enrollment cleanup")
		}
		return nil
	}
	a.execute(createRequest())
	admitted(t, a)
	task.ready()
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == Sharing })
	setup := setupRequest()
	setup.OperationID = ""
	if reply := a.execute(setup); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	<-entered
	if err := a.close().Err; err != nil {
		t.Fatal(err)
	}
	if !revoked || task.Snapshot().Result.StopReason != engine.ApplicationClosed {
		t.Fatal("shutdown lost the enrollment cleanup or the application close reason")
	}
}

func TestShutdownCancelsAndJoinsSetupWithoutLateAdmission(t *testing.T) {
	a, _, starts := fixture(t)
	a.deps.load = func() (relayconfig.Config, error) { return relayconfig.Config{}, nil }
	a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
		return nil, engine.ErrNetworkUnavailable
	}
	entered, joined := make(chan struct{}), make(chan struct{})
	a.deps.setup = func(ctx context.Context, _ SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		close(entered)
		<-ctx.Done()
		close(joined)
		return SetupResult{}, nil // A provider can finish successfully concurrently with cancellation.
	}
	a.execute(createRequest())
	awaitShare(t, a, "operation", func(s Share) bool { return s.State == AwaitingNetwork })
	a.execute(setupRequest())
	<-entered
	if err := a.close().Err; err != nil {
		t.Fatal(err)
	}
	select {
	case <-joined:
	default:
		t.Fatal("shutdown returned before setup joined")
	}
	if starts.Load() != 0 {
		t.Fatal("shutdown admitted a late share")
	}
}

func TestSnapshotQueueCoalescesAndReadsDoNotAdvanceRevision(t *testing.T) {
	a, _, _ := fixture(t)
	queue, unsubscribe := a.subscribe()
	defer unsubscribe()
	a.execute(Request{Command: "cancel", OperationID: "first"})
	a.execute(Request{Command: "cancel", OperationID: "second"})
	latest := a.snapshot()
	if len(queue.snapshots) != 1 {
		t.Fatal("snapshots accumulated")
	}
	queued := <-queue.snapshots
	if queued.Revision != latest.Revision || len(queued.Shares) != 2 {
		t.Fatal("coalescing lost state")
	}
	for range 10 {
		if a.snapshot().Revision != latest.Revision {
			t.Fatal("read advanced revision")
		}
	}
	if len(queue.snapshots) != 0 {
		t.Fatal("unchanged state emitted notifications")
	}
}

func TestSetupSnapshotPropagatesRelayRemoved(t *testing.T) {
	a, _, _ := fixture(t)
	a.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		if input.Preference == nil || input.Preference.Action != "remove" {
			t.Errorf("unexpected setup input: %+v", input)
		}
		return SetupResult{RelayRemoved: true}, nil
	}
	reply := a.execute(Request{
		Command: "configure",
		Setup: &SetupInput{
			ID:         "setup:remove",
			Preference: &relayconfig.PreferenceEdit{Action: "remove", Value: "https://one.example"},
		},
	})
	if reply.Error != nil {
		t.Fatalf("configure rejected: %+v", reply.Error)
	}
	a.work.Wait()
	view := a.snapshot().Setup
	if view.State != "finished" || view.ID != "setup:remove" || !view.RelayRemoved || view.RelaySaved || view.FrontendSaved || view.Recovery != "" {
		t.Fatalf("unexpected setup view: %+v", view)
	}
}

func TestSetupRecoveryIsOnlyEmittedOnFailure(t *testing.T) {
	tests := []struct {
		name         string
		input        SetupInput
		result       SetupResult
		err          error
		wantState    string
		wantRecovery relaysetup.RecoveryAction
	}{
		{
			name:      "preference_finished",
			input:     SetupInput{ID: "setup:pref-ok", Preference: &relayconfig.PreferenceEdit{Action: "mode", Value: "selected"}},
			wantState: "finished",
		},
		{
			name:      "frontend_finished",
			input:     SetupInput{ID: "setup:front-ok", FrontURL: "https://front.example"},
			result:    SetupResult{FrontendSaved: true},
			wantState: "finished",
		},
		{
			name:         "preference_failed_without_relay_receipt",
			input:        SetupInput{ID: "setup:pref-fail", Preference: &relayconfig.PreferenceEdit{Action: "frontend", Value: "https://front.example"}},
			err:          errors.New("settings unwritable"),
			wantState:    "failed",
			wantRecovery: relaysetup.RecoveryRestart,
		},
		{
			name:      "relay_failed_with_receipt_remains_fail_closed",
			input:     SetupInput{ID: "setup:relay-fail", RelayURL: "https://relay.example", RelayOperation: relaysetup.AddProfile},
			result:    SetupResult{RelayURL: "https://relay.example"},
			err:       errors.New("relay failed"),
			wantState: "failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			var loggedRecovery relaysetup.RecoveryAction
			var loggedEvent bool
			a.deps.log = func(event string, fields any) {
				if event != "host.setup_completed" {
					return
				}
				loggedEvent = true
				loggedRecovery, _ = fields.(map[string]any)["recovery"].(relaysetup.RecoveryAction)
			}
			a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
				return tc.result, tc.err
			}
			reply := a.execute(Request{Command: "configure", Setup: &tc.input})
			if reply.Error != nil {
				t.Fatalf("configure rejected: %+v", reply.Error)
			}
			a.work.Wait()
			view := a.snapshot().Setup
			if view.State != tc.wantState || view.Recovery != tc.wantRecovery {
				t.Fatalf("setup view = %+v, want state=%q recovery=%q", view, tc.wantState, tc.wantRecovery)
			}
			if !loggedEvent || loggedRecovery != tc.wantRecovery {
				t.Fatalf("host.setup_completed recovery = %q (logged=%v), want %q", loggedRecovery, loggedEvent, tc.wantRecovery)
			}
			encoded, err := json.Marshal(view)
			if err != nil {
				t.Fatal(err)
			}
			hasRecoveryField := strings.Contains(string(encoded), `"recovery"`)
			if hasRecoveryField != (tc.wantRecovery != "") {
				t.Fatalf("wire setup JSON = %s, want recovery field=%v", encoded, tc.wantRecovery != "")
			}
		})
	}
}

func TestSetupInputValidateAnonymousCombinations(t *testing.T) {
	tests := []struct {
		name    string
		input   SetupInput
		wantErr bool
	}{
		{
			name:    "anonymous_with_preference",
			input:   SetupInput{ID: "s1", Anonymous: true, Preference: &relayconfig.PreferenceEdit{Action: "mode", Value: "automatic"}},
			wantErr: true,
		},
		{
			name:    "anonymous_without_relay_url",
			input:   SetupInput{ID: "s2", Anonymous: true, FrontURL: "https://front.example"},
			wantErr: true,
		},
		{
			name:    "anonymous_with_authorize_device",
			input:   SetupInput{ID: "s3", Anonymous: true, RelayURL: "https://relay.example", RelayOperation: relaysetup.AuthorizeDevice},
			wantErr: true,
		},
		{
			name:    "anonymous_with_access_key_and_front_url",
			input:   SetupInput{ID: "s4", Anonymous: true, RelayURL: "https://relay.example", RelayOperation: relaysetup.AddProfile, AccessKey: "secret", FrontURL: "https://front.example"},
			wantErr: true,
		},
		{
			name:    "anonymous_add_profile_valid",
			input:   SetupInput{ID: "s5", Anonymous: true, RelayURL: "https://relay.example", RelayOperation: relaysetup.AddProfile, FrontURL: "https://front.example"},
			wantErr: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			var ran atomic.Bool
			a.deps.setup = func(context.Context, SetupInput, func(relaysetup.Progress)) (SetupResult, error) {
				ran.Store(true)
				return SetupResult{RelayURL: tc.input.RelayURL, RelaySaved: true}, nil
			}
			reply := a.execute(Request{Command: "configure", Setup: &tc.input})
			a.work.Wait()
			if tc.wantErr {
				if reply.Error == nil || ran.Load() {
					t.Fatalf("expected synchronous rejection without running setup, got err=%v ran=%v", reply.Error, ran.Load())
				}
				return
			}
			if reply.Error != nil || !ran.Load() {
				t.Fatalf("expected valid anonymous setup to run, got err=%v ran=%v", reply.Error, ran.Load())
			}
		})
	}
}

func TestSetupFailureMapsInvalidProxySource(t *testing.T) {
	got := setupFailure(relaysetup.ErrInvalidProxySource)
	if got == nil || got.Code != "setup_proxy_source" {
		t.Fatalf("setupFailure(ErrInvalidProxySource) = %+v, want setup_proxy_source", got)
	}
}

type setupErrorWithCause struct {
	*relaysetup.SetupError
	cause error
}

func (e setupErrorWithCause) Error() string   { return e.cause.Error() }
func (e setupErrorWithCause) Unwrap() []error { return []error{e.SetupError, e.cause} }

func TestSetupFailureMapsSettingsChangedByRecovery(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode string
	}{
		{
			name: "recovery_cancel",
			err: setupErrorWithCause{
				SetupError: &relaysetup.SetupError{Recovery: relaysetup.Recovery{Action: relaysetup.RecoveryCancel}},
				cause:      relaysetup.ErrSettingsChanged,
			},
			wantCode: "setup_settings_changed_pending",
		},
		{
			name: "recovery_restart",
			err: setupErrorWithCause{
				SetupError: &relaysetup.SetupError{Recovery: relaysetup.Recovery{Action: relaysetup.RecoveryRestart}},
				cause:      relaysetup.ErrSettingsChanged,
			},
			wantCode: "setup_settings_changed",
		},
		{
			name: "recovery_blocked",
			err: setupErrorWithCause{
				SetupError: &relaysetup.SetupError{Recovery: relaysetup.Recovery{Action: relaysetup.RecoveryBlocked}},
				cause:      relaysetup.ErrSettingsChanged,
			},
			wantCode: "setup_settings_changed",
		},
		{
			name:     "unwrapped_settings_changed",
			err:      relaysetup.ErrSettingsChanged,
			wantCode: "setup_settings_changed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := setupFailure(tc.err)
			if got == nil || got.Code != tc.wantCode {
				t.Fatalf("setupFailure(%v) = %+v, want code %q", tc.err, got, tc.wantCode)
			}
		})
	}
}

func TestSetupFailurePreservesRevocationPendingOverSuperseded(t *testing.T) {
	wrapped := fmt.Errorf("%w: %w", relaysetup.ErrRevocationPending, relaysetup.ErrSetupSuperseded)
	got := setupFailure(wrapped)
	if got == nil || got.Code != "setup_revocation_pending" || got.ConnectionProblem != "" {
		t.Fatalf("setupFailure(revocation+superseded) = %+v, want setup_revocation_pending without connection problem", got)
	}
	if superseded := setupFailure(relaysetup.ErrSetupSuperseded); superseded == nil || superseded.Code != "setup_superseded" {
		t.Fatalf("setupFailure(superseded) = %+v, want setup_superseded", superseded)
	}
}

func TestFinishSetupStopPrioritizesRevocationPendingOverSuperseded(t *testing.T) {
	a, _, _ := fixture(t)
	a.deps.stopSetup = func(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error {
		return fmt.Errorf("%w: %w", relaysetup.ErrRevocationPending, relaysetup.ErrSetupSuperseded)
	}
	a.mu.Lock()
	a.setup = SetupView{ID: "setup:1", State: "cancelling", RelayURL: "https://relay.example"}
	a.mu.Unlock()
	a.finishSetupStop(relaysetup.PairingReceipt{OperationID: "op-1"}, relaysetup.AbandonPairing)
	view := a.snapshot().Setup
	if view.State != "failed" || view.Recovery != relaysetup.RecoveryRevoke ||
		view.Error == nil || view.Error.Code != "setup_revocation_pending" {
		t.Fatalf("unexpected setup view after wrapped revocation failure: %+v", view)
	}
}
