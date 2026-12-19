package desktop

import (
	"context"
	"testing"

	"github.com/windshare/windshare/engine/relaysetup"
)

func TestConsoleApprovalIsScopedToRunningSetup(t *testing.T) {
	app, _, _ := fixture(t)
	prompt := relaysetup.ConsoleConfirmation{RelayOrigin: "https://chosen.example", ConsoleOrigin: "https://console.example", DeviceName: "Laptop"}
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
			return s.Setup.Step.Prompt != nil && *s.Setup.Step.Prompt == prompt
		})
	}
	start("setup:1")
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "setup:1"}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "cancelled" || view.Step.Prompt != nil {
		t.Fatal(view)
	}
	start("setup:2")
	app.execute(Request{Command: "confirm_console", SetupID: "setup:1"})
	if app.snapshot().Setup.Step.Prompt == nil {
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
	if view := app.snapshot().Setup; view.State != "finished" || !view.RelaySaved || view.Step.Prompt != nil {
		t.Fatal(view)
	}
}

func TestApprovalSurvivesPollingUntilInstallation(t *testing.T) {
	app, _, _ := fixture(t)
	app.deps.setup = func(_ context.Context, input SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
		approval := &relaysetup.DeviceApproval{Source: relaysetup.ApprovalNew, UserCode: "PAIR", VerificationURL: "https://console.example/approve", GuestAvailable: true}
		report(relaysetup.Progress{Approval: approval})
		report(relaysetup.Progress{Stage: "authorization_pending"})
		if step := app.snapshot().Setup.Step; step.Kind != stepApproval || step.Approval == nil || *step.Approval != *approval {
			t.Error("polling replaced a pending user decision", step)
		}
		report(relaysetup.Progress{Stage: relaysetup.StageInstalling})
		report(relaysetup.Progress{Stage: "temporarily_unavailable"})
		if step := app.snapshot().Setup.Step; step.Kind != relaysetup.StageInstalling || step.Approval != nil || step.Prompt != nil {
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
