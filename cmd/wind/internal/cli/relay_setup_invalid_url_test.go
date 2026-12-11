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
			{"https://relay.0", "relay setup: invalid relay URL: host \"relay.0\" ends in a number"},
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
}
