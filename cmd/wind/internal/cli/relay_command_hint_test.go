package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestOfferedFrontendHintQuotesAndSuppressesUnsafeShellArguments(t *testing.T) {
	tests := []struct {
		name    string
		offered string
		windows bool
		want    string
		wantOK  bool
	}{
		{
			name:    "plain URL stays bare on POSIX",
			offered: "https://front.example:8443/app",
			want:    "Use your receiver website: wind relay frontend https://front.example:8443/app",
			wantOK:  true,
		},
		{
			name:    "plain URL stays bare on Windows",
			offered: "https://front.example:8443/app",
			windows: true,
			want:    "Use your receiver website: wind relay frontend https://front.example:8443/app",
			wantOK:  true,
		},
		{
			name:    "IPv6 URL is single-quoted on POSIX",
			offered: "https://[2001:db8::1]:8443/app",
			want:    "Use your receiver website: wind relay frontend 'https://[2001:db8::1]:8443/app'",
			wantOK:  true,
		},
		{
			name:    "IPv6 URL is double-quoted on Windows",
			offered: "https://[2001:db8::1]:8443/app",
			windows: true,
			want:    `Use your receiver website: wind relay frontend "https://[2001:db8::1]:8443/app"`,
			wantOK:  true,
		},
		{
			name:    "semicolon payload is single-quoted on POSIX",
			offered: "https://relay.example/;id",
			want:    "Use your receiver website: wind relay frontend 'https://relay.example/;id'",
			wantOK:  true,
		},
		{
			name:    "ampersand payload is double-quoted on Windows",
			offered: "https://relay.example/&calc",
			windows: true,
			want:    `Use your receiver website: wind relay frontend "https://relay.example/&calc"`,
			wantOK:  true,
		},
		{
			name:    "single quotes are safely escaped on POSIX",
			offered: "https://relay.example/';id;'",
			want:    `Use your receiver website: wind relay frontend 'https://relay.example/'\'';id;'\'''`,
			wantOK:  true,
		},
		{
			name:    "command substitution is single-quoted on POSIX",
			offered: "https://relay.example/$(id)",
			want:    "Use your receiver website: wind relay frontend 'https://relay.example/$(id)'",
			wantOK:  true,
		},
		{
			name:    "dollar expansion is suppressed on Windows",
			offered: "https://relay.example/$(calc)",
			windows: true,
		},
		{
			name:    "backtick escape is suppressed on Windows",
			offered: "https://relay.example/`calc`",
			windows: true,
		},
		{
			name:    "percent expansion is suppressed on Windows",
			offered: "https://relay.example/%COMSPEC%",
			windows: true,
		},
		{
			name:    "double quote breakout is suppressed on Windows",
			offered: `https://relay.example/"&calc`,
			windows: true,
		},
		{
			name:    "smart quote breakout is suppressed on Windows",
			offered: "https://relay.example/\u201c;calc",
			windows: true,
		},
		{
			name:    "bidi control is suppressed on POSIX",
			offered: "https://relay.example/\u202eid",
		},
		{
			name:    "bidi control is suppressed on Windows",
			offered: "https://relay.example/\u202eid",
			windows: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := offeredFrontendHint(test.offered, test.windows)
			if ok != test.wantOK || got != test.want {
				t.Fatalf("offeredFrontendHint(%q, %v) = (%q, %v), want (%q, %v)", test.offered, test.windows, got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestRelayAddQuotesOrSuppressesRemoteOfferedFrontend(t *testing.T) {
	const relayURL = "https://open.example"
	tests := []struct {
		name           string
		offered        string
		wantHint       string
		expectSuppress bool
	}{
		{
			name:     "plain offered frontend stays bare",
			offered:  "https://self.example",
			wantHint: "Use your receiver website: wind relay frontend https://self.example",
		},
		{
			name:    "metacharacter offered frontend is quoted for host shell",
			offered: "https://open.example/;id",
			wantHint: func() string {
				if hostShellIsWindows() {
					return `Use your receiver website: wind relay frontend "https://open.example/;id"`
				}
				return "Use your receiver website: wind relay frontend 'https://open.example/;id'"
			}(),
		},
		{
			name:           "command substitution offered frontend is suppressed on Windows or single-quoted on POSIX",
			offered:        "https://open.example/$(calc)",
			wantHint:       "Use your receiver website: wind relay frontend 'https://open.example/$(calc)'",
			expectSuppress: hostShellIsWindows(),
		},
		{
			name:           "bidi offered frontend hint is suppressed",
			offered:        "https://open.example/\u202eid",
			expectSuppress: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/.well-known/windshare" {
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"version":      1,
					"access":       "open",
					"relay_url":    relayURL,
					"frontend_url": test.offered,
				})
			}))
			app, stdout, stderr := newRelayTestApp(t, server.Client())
			if code := app.Run(t.Context(), []string{"relay", "add", relayURL}); code != ExitOK || stdout.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			out := stderr.String()
			if test.expectSuppress {
				if strings.Contains(out, "Use your receiver website:") || strings.Contains(out, "wind relay frontend") {
					t.Fatalf("unsafe offered frontend was not suppressed:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, test.wantHint+"\n") {
				t.Fatalf("stderr missing %q:\n%s", test.wantHint, out)
			}
			if strings.ContainsAny(test.offered, ";$") && strings.Contains(out, "wind relay frontend "+test.offered) {
				t.Fatalf("remote metacharacter frontend appeared unquoted:\n%s", out)
			}
		})
	}
}

func TestSelectedModeNoEnabledRelayWarningQuotesWithoutGluedPunctuation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		relayURL  string
		windows   bool
		wantToken string
	}{
		{name: "plain posix", relayURL: "https://own.example", wantToken: "https://own.example"},
		{name: "plain windows", relayURL: "https://own.example", windows: true, wantToken: "https://own.example"},
		{name: "ipv6 posix", relayURL: "https://[::1]:8443", wantToken: "'https://[::1]:8443'"},
		{name: "ipv6 windows", relayURL: "https://[::1]:8443", windows: true, wantToken: `"https://[::1]:8443"`},
		{name: "percent path windows fallback", relayURL: "https://own.example/a%20b", windows: true, wantToken: "<url>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := selectedModeNoEnabledRelayWarning([]relayconfig.RelayView{{URL: tc.relayURL}}, tc.windows)
			wantCmd := "wind relay enable " + tc.wantToken
			if !strings.HasSuffix(got, wantCmd) {
				t.Fatalf("warning %q does not end cleanly with %q", got, wantCmd)
			}
			for _, glued := range []string{wantCmd + ".", wantCmd + ","} {
				if strings.Contains(got, glued) {
					t.Fatalf("warning %q glued punctuation onto command (%q)", got, glued)
				}
			}
		})
	}
}

func TestSavedRelayQueryStaysPrivateAcrossRepairAndUse(t *testing.T) {
	const saved = "https://own.example/é%2Fx?route=private%20token"
	const previous = "https://own.example/%C3%A9/x?route=private%20token"
	const key = "private-access-key"
	config, err := relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"` + saved + `","access_key":"` + key + `"}],
		"active_relays":["` + saved + `"],"configured_relays_only":true}`))
	if err != nil {
		t.Fatal(err)
	}
	app, stdout, stderr := newRelayTestApp(t, nil)
	store := app.engineConfig.RelaySetup.Store
	if _, err := store.Update(t.Context(), func(s *relaysetup.Snapshot) error {
		s.Config = config
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app.loadShareConfig = func() (relayconfig.Config, error) {
		s, err := store.Load()
		return s.Config, err
	}
	run := func(args ...string) string {
		t.Helper()
		stderr.Reset()
		if code := app.Run(t.Context(), append([]string{"relay"}, args...)); code != ExitOK {
			t.Fatalf("relay %s failed with %d", args[0], code)
		}
		if stdout.Len() != 0 || strings.Contains(stderr.String(), "route=") || strings.Contains(stderr.String(), "private") {
			t.Fatalf("relay %s exposed routing or authentication data", args[0])
		}
		return stderr.String()
	}
	repair := config.MountRepairs()[0].Reference
	if !strings.Contains(run("list"), repair) {
		t.Fatal("missing repair reference")
	}
	const current = "https://own.example/%C3%A9%2Fx?route=private%20token"
	currentRef := relayconfig.SavedRelayTarget(current)
	if !strings.Contains(run("add", saved, "--access-key", "private-new-key"), currentRef) {
		t.Fatal("missing reference for separately authorized relay")
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "remove", saved}); code != ExitUsage ||
		strings.Contains(stderr.String(), "private") || strings.Contains(stderr.String(), "route=") {
		t.Fatal("ambiguous removal succeeded or exposed routing data")
	}
	if !strings.Contains(run("remove", currentRef), repair) {
		t.Fatal("removing the current relay lost the original credential")
	}
	target := relayconfig.SavedRelayTarget(previous)
	if !strings.Contains(run("confirm-previous", repair), target) || !strings.Contains(run("list"), target) {
		t.Fatal("missing saved relay reference after confirmation")
	}
	if !strings.Contains(run("disable", target), "wind relay enable "+target) {
		t.Fatal("disabled relay has no usable enable command")
	}
	request, outcome := app.parseShareRequest([]string{"sample", "--relay", target})
	got := request.relayIntent.Candidates()
	if outcome != requestParseReady || len(got) != 1 || got[0].PublicURL != previous || got[0].AccessKey != key {
		t.Fatal("explicit selection lost the confirmed target or its credential")
	}
	run("enable", target)
	run("remove", target)
	run("add", "https://own.example/%C3%A9/x?route=replacement", "--access-key", key)
	if _, outcome := app.parseShareRequest([]string{"sample", "--relay", target}); outcome != requestParseUsageFailure {
		t.Fatal("stale reference selected a different route")
	}
	if code := app.Run(t.Context(), []string{"relay", "remove", target}); code != ExitUsage {
		t.Fatal("stale reference accepted for removal")
	}
	after, err := store.Load()
	if err != nil || len(after.Profiles) != 1 || !strings.HasSuffix(after.Profiles[0].PublicURL, "?route=replacement") {
		t.Fatal("stale reference affected replacement relay", err)
	}
}

func TestRelayOutputBoundariesPreserveMultiLineUsageAndEscapeSingleLineFields(t *testing.T) {
	newApp := func() (*App, *bytes.Buffer) {
		var stderr bytes.Buffer
		app := &App{
			Stderr: &stderr,
			terminalCapabilities: terminalcanvas.CapabilityProviderFunc(func() terminalcanvas.Capabilities {
				return terminalcanvas.Capabilities{}
			}),
		}
		t.Cleanup(app.closeTerminalOutput)
		return app, &stderr
	}

	t.Run("relay usage remains multi-line", func(t *testing.T) {
		for _, args := range [][]string{{"--help"}, {"list", "--help"}} {
			app, stderr := newApp()
			if code := app.runRelay(t.Context(), args); code != ExitOK {
				t.Fatalf("runRelay(%v) exit=%d stderr=%q", args, code, stderr.String())
			}
			if !strings.HasPrefix(stderr.String(), "Usage:\n  wind relay add ") || strings.Contains(stderr.String(), `\n`) {
				t.Fatalf("runRelay(%v) lost multi-line formatting: %q", args, stderr.String())
			}
		}
	})

	t.Run("approval presentation keeps each field on one escaped line", func(t *testing.T) {
		app, stderr := newApp()
		app.presentRelayApproval(relaysetup.DeviceApproval{
			VerificationURL: "https://console.example/?code=ABCD",
			UserCode:        "ABCD-EFGH\nApprove this device: https://evil.example",
		})
		want := "Approve this device: https://console.example/?code=ABCD\n" +
			`Device code: ABCD-EFGH\nApprove this device: https://evil.example` + "\n"
		if got := stderr.String(); got != want {
			t.Fatalf("stderr=%q want=%q", got, want)
		}

		stderr.Reset()
		app.presentRelayApproval(relaysetup.DeviceApproval{
			ServiceLogin:    &relaysetup.ServiceLogin{Status: relaysetup.LoginAvailable, Host: "login.example", URL: "https://login.example/device"},
			VerificationURL: "https://console.example/?code=ABCD",
			UserCode:        "ABCD\r\x1b[31m",
		})
		wantLogin := "Sign in with login.example: https://login.example/device\n" +
			"Pair as node owner: https://console.example/?code=ABCD\n" +
			`Device code: ABCD\r\x1b[31m` + "\n"
		if got := stderr.String(); got != wantLogin {
			t.Fatalf("stderr=%q want=%q", got, wantLogin)
		}
	})
}
