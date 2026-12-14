package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestRelaySetupRejectsMalformedAddressWithDetailAndUsageExit(t *testing.T) {
	for _, operation := range [][]string{{"add", "--anonymous"}, {"add"}, {"onboard", "--no-browser"}} {
		for _, test := range []struct {
			address string
			want    string
		}{
			{"127.0.0.1:8484", "relay setup: invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL"},
			{"ftp://relay.example", "relay setup: invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL"},
			{"https://relay.example ", "relay setup: invalid relay URL: contains whitespace or invisible spacing"},
			{"https://my relay.example", "relay setup: invalid relay URL: contains whitespace or invisible spacing"},
			{"https://relay.example/my team", "relay setup: invalid relay URL: contains whitespace or invisible spacing"},
			{"https://relay.example:", `relay setup: invalid relay URL: port cannot be empty`},
			{"https://relay.example:?share_id=1", `relay setup: invalid relay URL: port cannot be empty`},
			{"https://relay.example?x=1", "relay setup: invalid relay URL: relay discovery does not accept query parameters; use the relay base URL"},
			{"https://relay.example?share_id=1", "relay setup: invalid relay URL: relay discovery does not accept query parameters; use the relay base URL"},
			{"https://relay.0", `relay setup: invalid relay URL: host "relay.0" ends in a number`},
		} {
			t.Run(strings.Join(operation, " ")+" "+test.address, func(t *testing.T) {
				store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
				var stdout, stderr bytes.Buffer
				app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
					Store: relaysetup.FileStore{Settings: store},
				}}}
				t.Cleanup(app.closeTerminalOutput)
				args := append([]string{"relay", operation[0], test.address}, operation[1:]...)
				code := app.Run(t.Context(), args)
				if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), test.want) {
					t.Fatalf("exit=%d stdout=%q stderr=%q, want ExitUsage and prefix %q", code, stdout.String(), stderr.String(), test.want)
				}
				after, err := store.Load()
				if err != nil || len(after.Profiles) != 0 {
					t.Fatalf("saved config changed: %+v err=%v", after, err)
				}
			})
		}
	}

	t.Run("add --access-key keeps routing query and rejects share_id and empty port", func(t *testing.T) {
		store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
		var stdout, stderr bytes.Buffer
		app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
			Store: relaysetup.FileStore{Settings: store},
		}}}
		t.Cleanup(app.closeTerminalOutput)

		code := app.Run(t.Context(), []string{"relay", "add", "https://relay.example?share_id=1", "--access-key", "secret"})
		const wantShareID = `relay setup: invalid relay URL: cannot include reserved "share_id" query parameter`
		if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), wantShareID) {
			t.Fatalf("share_id exit=%d stdout=%q stderr=%q, want ExitUsage and prefix %q", code, stdout.String(), stderr.String(), wantShareID)
		}

		stderr.Reset()
		code = app.Run(t.Context(), []string{"relay", "add", "https://relay.example:", "--access-key", "secret"})
		const wantEmptyPort = `relay setup: invalid relay URL: port cannot be empty`
		if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), wantEmptyPort) {
			t.Fatalf("empty port exit=%d stdout=%q stderr=%q, want ExitUsage and prefix %q", code, stdout.String(), stderr.String(), wantEmptyPort)
		}

		stderr.Reset()
		code = app.Run(t.Context(), []string{"relay", "cancel", "https://relay.example:"})
		const wantCancelEmptyPort = `relay cancel: invalid relay URL: port cannot be empty`
		if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), wantCancelEmptyPort) {
			t.Fatalf("cancel empty port exit=%d stdout=%q stderr=%q, want ExitUsage and prefix %q", code, stdout.String(), stderr.String(), wantCancelEmptyPort)
		}

		stderr.Reset()
		code = app.Run(t.Context(), []string{"relay", "add", "https://relay.example?route=eu", "--access-key", "secret"})
		if code != ExitOK || stdout.Len() != 0 {
			t.Fatalf("routing query exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		after, err := store.Load()
		if err != nil || len(after.Profiles) != 1 || after.Profiles[0].PublicURL != "https://relay.example?route=eu" {
			t.Fatalf("saved config = %+v err=%v", after, err)
		}
	})
}
