package desktop

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/windshare/windshare/engine/relaysetup"
)

func TestConsoleApprovalIsScopedToRunningSetup(t *testing.T) {
	app, _, _ := fixture(t)
	prompt := relaysetup.ConsoleConfirmation{RelayBaseURL: "https://chosen.example", ConsoleOrigin: "https://console.example", DeviceName: "Laptop"}
	app.deps.setup = func(ctx context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		err := input.confirmConsole(ctx, prompt)
		return SetupResult{RelayURL: input.RelayURL, RelaySaved: err == nil}, err
	}
	start := func(id string) {
		t.Helper()
		request := setupRequest()
		request.Setup.ID = id
		request.OperationID = ""
		if reply := app.execute(request); reply.Error != nil {
			t.Fatal(reply.Error)
		}
		waitSnapshotCondition(t, app, func(s Snapshot) bool {
			return s.Setup.Step.Prompt() != nil && *s.Setup.Step.Prompt() == prompt
		})
	}
	start("setup:1")
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "setup:1"}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "cancelled" || view.Step.Prompt() != nil {
		t.Fatal(view)
	}
	start("setup:2")
	app.execute(Request{Command: "confirm_console", SetupID: "setup:1"})
	if app.snapshot().Setup.Step.Prompt() == nil {
		t.Fatal("old command confirmed a new console")
	}
	confirm := Request{Command: "confirm_console", SetupID: "setup:2"}
	if reply := app.execute(confirm); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if reply := app.execute(confirm); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if view := app.snapshot().Setup; view.State != "finished" || !view.RelaySaved || view.Step.Prompt() != nil {
		t.Fatal(view)
	}
}

func TestApprovalSurvivesPollingUntilInstallation(t *testing.T) {
	app, _, _ := fixture(t)
	app.deps.setup = func(_ context.Context, input SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
		approval := &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew, UserCode: "PAIR", VerificationURL: "https://console.example/approve", GuestAvailable: true}
		report(relaysetup.Progress{Approval: approval})
		report(relaysetup.Progress{Stage: "temporarily_unavailable", PollingChange: relaysetup.PollRetrying})
		report(relaysetup.Progress{Stage: "authorization_pending", ApprovalLimitNotice: relaysetup.ApprovalAccountFull, PollingChange: relaysetup.PollRecovered})
		if step := app.snapshot().Setup.Step; step.retrying || step.lastApprovalLimit != relaysetup.ApprovalAccountFull {
			t.Error("approval limit and connection recovery must be visible together", step)
		}
		report(relaysetup.Progress{Stage: "temporarily_unavailable", PollingChange: relaysetup.PollRetrying})
		updated := *approval
		updated.ServiceLogin = &relaysetup.ServiceLogin{Status: relaysetup.LoginUnavailable}
		report(relaysetup.Progress{Approval: &updated})
		if step := app.snapshot().Setup.Step; !step.retrying || step.lastApprovalLimit != relaysetup.ApprovalAccountFull || step.Approval() == nil || *step.Approval() != updated {
			t.Error("account lookup lost retry state or approval", step)
		}
		report(relaysetup.Progress{Stage: "authorization_pending", PollingChange: relaysetup.PollRecovered})
		recovered := app.snapshot().Setup.Step
		if recovered.lastApprovalLimit != relaysetup.ApprovalAccountFull {
			t.Error("connection recovery cleared the last approval limit without a new notice", recovered)
		}
		if recovered.retrying || recovered.Kind() != "awaiting_approval" || recovered.Approval() == nil || *recovered.Approval() != updated {
			t.Error("polling replaced a pending user decision", recovered)
		}
		report(relaysetup.Progress{Stage: relaysetup.StageInstalling})
		report(relaysetup.Progress{Stage: "temporarily_unavailable", PollingChange: relaysetup.PollRetrying})
		if step := app.snapshot().Setup.Step; !step.retrying || step.lastApprovalLimit != "" || step.Kind() != relaysetup.StageInstalling || step.Approval() != nil || step.Prompt() != nil {
			t.Error("stale decision remained during installation", step)
		}
		return SetupResult{RelayURL: input.RelayURL, RelaySaved: true}, nil
	}
	request := setupRequest()
	request.OperationID = ""
	if reply := app.execute(request); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "finished" || view.Step != (SetupStep{}) {
		t.Fatal(view)
	}
}

// Rust decodes a tagged enum. Exercise the host projection, including omission
// of a completed step, independently of the desktop UI.
func TestSetupStepWireProjection(t *testing.T) {
	prompt := relaysetup.ConsoleConfirmation{RelayBaseURL: "https://relay.example", ConsoleOrigin: "https://console.example", DeviceName: "Laptop"}
	approval := relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew, UserCode: "PAIR", VerificationURL: "https://console.example/approve"}
	type wireStep struct {
		Kind              string
		Prompt            *relaysetup.ConsoleConfirmation
		Approval          *relaysetup.DeviceApproval
		Retrying          bool
		LastApprovalLimit relaysetup.ApprovalLimit `json:"last_approval_limit"`
	}
	for _, tc := range []struct {
		step SetupStep
		want *wireStep
	}{
		{SetupStep{state: confirmConsoleStep(prompt)}, &wireStep{Kind: "confirm_console", Prompt: &prompt}},
		{SetupStep{state: deviceApprovalStep(approval)}, &wireStep{Kind: "awaiting_approval", Approval: &approval}},
		{SetupStep{state: deviceApprovalStep(approval), lastApprovalLimit: relaysetup.ApprovalAccountFull},
			&wireStep{Kind: "awaiting_approval", Approval: &approval, LastApprovalLimit: relaysetup.ApprovalAccountFull}},
		{SetupStep{state: deviceApprovalStep(approval), lastApprovalLimit: relaysetup.ApprovalNodeFull},
			&wireStep{Kind: "awaiting_approval", Approval: &approval, LastApprovalLimit: relaysetup.ApprovalNodeFull}},
		{SetupStep{state: stepInstalling, retrying: true}, &wireStep{Kind: "installing", Retrying: true}},
		{SetupStep{}, nil},
	} {
		data, err := json.Marshal(SetupView{Step: tc.step})
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Step *wireStep }
		if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got.Step, tc.want) {
			t.Fatalf("step %q projected as %s: %v", tc.step.Kind(), data, err)
		}
	}
}
