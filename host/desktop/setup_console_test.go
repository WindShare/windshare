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
			return s.Setup.ConsoleConfirmation != nil && *s.Setup.ConsoleConfirmation == prompt
		})
	}
	start("setup:1")
	if reply := app.execute(Request{Command: "cancel_setup", SetupID: "setup:1"}); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	if view := app.snapshot().Setup; view.State != "cancelled" || view.ConsoleConfirmation != nil {
		t.Fatal(view)
	}
	start("setup:2")
	app.execute(Request{Command: "confirm_console", SetupID: "setup:1"})
	if app.snapshot().Setup.ConsoleConfirmation == nil {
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
	if view := app.snapshot().Setup; view.State != "finished" || !view.RelaySaved || view.ConsoleConfirmation != nil {
		t.Fatal(view)
	}
}
