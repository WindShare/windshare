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

func TestInterruptedRelaySetupHintQuotesRelayURLWithoutGluedPunctuation(t *testing.T) {
	actions := []relaysetup.RecoveryAction{
		relaysetup.RecoveryContinue,
		relaysetup.RecoveryCancel,
		relaysetup.RecoveryRetryCancel,
		relaysetup.RecoveryRevoke,
		relaysetup.RecoveryBlocked,
	}
	cases := []struct {
		name      string
		relayURL  string
		windows   bool
		wantToken string
	}{
		{name: "plain posix", relayURL: "https://relay.example", wantToken: "https://relay.example"},
		{name: "plain windows", relayURL: "https://relay.example", windows: true, wantToken: "https://relay.example"},
		{name: "ipv6 posix", relayURL: "https://[2001:db8::1]:8443", wantToken: "'https://[2001:db8::1]:8443'"},
		{name: "ipv6 windows", relayURL: "https://[2001:db8::1]:8443", windows: true, wantToken: `"https://[2001:db8::1]:8443"`},
		{name: "query percent posix", relayURL: "https://relay.example?k=a%20b", wantToken: "'https://relay.example?k=a%20b'"},
		{name: "query percent windows fallback", relayURL: "https://relay.example?k=a%20b", windows: true, wantToken: "<url>"},
	}

	for _, action := range actions {
		for _, tc := range cases {
			t.Run(string(action)+"/"+tc.name, func(t *testing.T) {
				got := interruptedRelaySetupHint(relaysetup.Recovery{Action: action, RelayURL: tc.relayURL}, tc.windows)
				wantCmd := "wind relay cancel " + tc.wantToken
				if !strings.Contains(got, wantCmd) {
					t.Fatalf("hint %q missing %q", got, wantCmd)
				}
				for _, glued := range []string{wantCmd + ".", wantCmd + ","} {
					if strings.Contains(got, glued) {
						t.Fatalf("hint %q glued punctuation onto command (%q)", got, glued)
					}
				}
				if action == relaysetup.RecoveryBlocked {
					wantDisplay := "Finish the pending setup for " + tc.relayURL + ","
					if !strings.Contains(got, wantDisplay) {
						t.Fatalf("blocked hint %q altered non-command display URL (want %q)", got, wantDisplay)
					}
				}
			})
		}
	}

	if got := interruptedRelaySetupHint(relaysetup.Recovery{Action: relaysetup.RecoveryRestart}, false); !strings.Contains(got, "start again") {
		t.Fatalf("restart hint = %q", got)
	}
	if got := interruptedRelaySetupHint(relaysetup.Recovery{Action: relaysetup.RecoveryUnknown}, false); !strings.Contains(got, "could not be confirmed") {
		t.Fatalf("unknown hint = %q", got)
	}
	for _, action := range []relaysetup.RecoveryAction{relaysetup.RecoveryReplace, relaysetup.RecoveryBlocked} {
		got := interruptedRelaySetupHint(relaysetup.Recovery{Action: action, RelayURL: "https://relay.example", SettingsChanged: true}, false)
		if !strings.Contains(got, "wind relay cancel https://relay.example") || strings.Contains(got, "Finish the pending setup") {
			t.Fatalf("%s settings-changed hint = %q, want cancel-first guidance", action, got)
		}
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
		{name: "percent query windows fallback", relayURL: "https://own.example?k=%20", windows: true, wantToken: "<url>"},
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

	t.Run("interrupted blocked hint stays one escaped line", func(t *testing.T) {
		app, stderr := newApp()
		app.writeRelaySetupHint(t.Context(), &relaysetup.SetupError{
			Recovery: relaysetup.Recovery{
				Action:   relaysetup.RecoveryBlocked,
				RelayURL: "https://relay.example\r\nFAKE\x1b[31m\u202e",
			},
		})
		want := `Finish the pending setup for https://relay.example\r\nFAKE\x1b[31m\u202e, or cancel it with: wind relay cancel <url>` + "\n"
		if got := stderr.String(); got != want {
			t.Fatalf("stderr=%q want=%q", got, want)
		}
	})

	t.Run("approval presentation keeps each field on one escaped line", func(t *testing.T) {
		app, stderr := newApp()
		app.presentRelayApproval(t.Context(), relaysetup.DeviceApproval{
			VerificationURL: "https://console.example/?code=ABCD",
			UserCode:        "ABCD-EFGH\nApprove this device: https://evil.example",
		}, true)
		want := "Approve this device: https://console.example/?code=ABCD\n" +
			`Device code: ABCD-EFGH\nApprove this device: https://evil.example` + "\n"
		if got := stderr.String(); got != want {
			t.Fatalf("stderr=%q want=%q", got, want)
		}

		stderr.Reset()
		app.presentRelayApproval(t.Context(), relaysetup.DeviceApproval{
			ServiceLogin:    &relaysetup.ServiceLogin{Status: relaysetup.LoginAvailable, Host: "login.example", URL: "https://login.example/device"},
			VerificationURL: "https://console.example/?code=ABCD",
			UserCode:        "ABCD\r\x1b[31m",
		}, true)
		wantLogin := "Sign in with login.example: https://login.example/device\n" +
			"Pair as node owner: https://console.example/?code=ABCD\n" +
			`Device code: ABCD\r\x1b[31m` + "\n"
		if got := stderr.String(); got != wantLogin {
			t.Fatalf("stderr=%q want=%q", got, wantLogin)
		}
	})
}
