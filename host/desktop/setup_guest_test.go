package desktop

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestGuestSwitchPreservesConcurrentSettings(t *testing.T) {
	const other = "https://other.example"
	for _, scenario := range []string{"new-key", "removed", "full-import", "unrelated-edit"} {
		t.Run(scenario, func(t *testing.T) {
			settings := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "settings.json")}
			// The remote dismissal is between the user's click and local guest
			// installation. A second client is free to edit the same file here.
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin := "http://" + r.Host
				var reply any = struct{}{}
				switch r.URL.Path {
				case "/.well-known/windshare":
					reply = map[string]any{"version": 1, "platform": "native", "access": "open", "relay_url": origin, "console_url": origin}
				case "/api/enrollments":
					reply = map[string]any{"enrollment_id": "original", "user_code": "PAIR", "verification_uri_complete": origin + "/approve", "expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 1000}
				case "/api/enrollments/claim":
					w.WriteHeader(http.StatusAccepted)
					reply = map[string]any{"error": "authorization_pending", "retry_after_ms": 1000}
				case "/api/enrollments/cancel":
					var err error
					switch scenario {
					case "new-key":
						cli := relaysetup.New(relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: settings}})
						_, err = cli.Run(t.Context(), relaysetup.Request{Operation: relaysetup.AddProfile, URL: origin, AccessKey: "new-key"}, nil)
					case "removed":
						_, err = settings.Update(t.Context(), func(c *relayconfig.Config) error { return c.RemoveRelay(origin) })
					case "full-import":
						// The imported document still omits the target. Only the import ID changes for it.
						err = settings.Replace(relayconfig.Config{Profiles: []relayprofile.Candidate{{PublicURL: other}}})
					case "unrelated-edit":
						_, err = settings.Update(t.Context(), func(c *relayconfig.Config) error {
							c.FrontURL = other
							return nil
						})
					}
					if err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected setup endpoint %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer relay.Close()
			if scenario == "removed" || scenario == "unrelated-edit" {
				if err := settings.Replace(relayconfig.Config{Profiles: []relayprofile.Candidate{{PublicURL: relay.URL, AccessKey: "old-key"}}}); err != nil {
					t.Fatal(err)
				}
			}
			app := pairingApp(t, settings, relaysetup.Dependencies{})
			input := SetupInput{ID: "guest", RelayURL: relay.URL, RelayOperation: relaysetup.AddProfile}
			run := app.deps.setup
			app.deps.setup = func(ctx context.Context, in SetupInput, report func(relaysetup.Progress)) (SetupResult, error) {
				return run(ctx, in, func(event relaysetup.Progress) {
					report(event)
					if event.Approval != nil {
						if reply := app.execute(Request{Command: "guest_setup", SetupID: input.ID}); reply.Error != nil {
							t.Error(reply.Error)
						}
					}
				})
			}
			submitPairing(t, app, input)
			app.work.Wait()
			view := app.snapshot().Setup
			saved, err := settings.Load()
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "unrelated-edit" {
				if !view.RelaySaved || view.State != "finished" || saved.FrontURL != other || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "" {
					t.Fatal("unrelated edit prevented a deliberate guest switch", view)
				}
				return
			}
			if view.State != "failed" || view.RelaySaved || view.Error == nil || view.Error.Code != "setup_settings_changed" {
				t.Fatal("stale guest setup did not report a conflict", view)
			}
			if scenario == "new-key" {
				if len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "new-key" {
					t.Fatal("guest displaced the new key")
				}
			} else if saved.ProfileNumber(relay.URL) != 0 || (scenario == "full-import" && saved.ProfileNumber(other) == 0) {
				t.Fatal("guest restored a removed or excluded relay")
			}
		})
	}
}
