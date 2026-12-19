package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestRelayCommandsInstallThroughEngineWithoutAdministratorAuthority(t *testing.T) {
	for _, operation := range []string{"add", "onboard"} {
		t.Run(operation, func(t *testing.T) {
			const relayURL = "https://relay.example"
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
					t.Error("client setup sent administrator authority")
				}
				var response any
				switch request.URL.Path {
				case "/.well-known/windshare":
					response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL,
						"console_url": relayURL, "frontend_url": relayURL}
				case "/api/enrollments":
					var body map[string]string
					if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body["device_name"] != "CLI device" {
						t.Error("command did not pass the device label", err)
					}
					response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
						"verification_uri_complete": relayURL + "/?code=ABCD-EFGH",
						"expires_at":                time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
				case "/api/enrollments/claim":
					response = map[string]string{"credential_id": "credential", "access_key": "cli-access-key-canary"}
				case "/api/enrollments/installed":
					response = map[string]bool{"ok": true}
				default:
					t.Error("unexpected setup endpoint", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			initial := relayconfig.Config{FrontURL: "https://chosen.example",
				Profiles:     []relayprofile.Candidate{{PublicURL: "https://public.example"}},
				ActiveRelays: []string{"https://public.example"}}
			if err := store.Save(initial); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			app := &App{
				Stdout: &stdout, Stderr: &stderr,
				openBrowser: func(_ context.Context, _ string) error {
					t.Error("headless command opened a browser")
					return nil
				},
				engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
					Store: relaysetup.FileStore{Settings: store}, HTTP: server.Client(), PublicHTTP: server.Client(),
				}},
			}
			t.Cleanup(app.closeTerminalOutput)
			if code := app.Run(t.Context(), []string{"relay", operation, relayURL, "--name", "CLI device", "--no-browser"}); code != ExitOK {
				t.Fatal("setup failed", code, stderr.String())
			}
			saved, err := store.Load()
			if err != nil || len(saved.Profiles) != 2 ||
				saved.Profiles[1].AccessKey != "cli-access-key-canary" || saved.FrontURL != initial.FrontURL {
				t.Fatal("setup did not persist a complete profile", err)
			}
			expectedSelection := append(slices.Clone(initial.ActiveRelays), relayURL)
			if !slices.Equal(saved.ActiveRelays, expectedSelection) {
				t.Fatalf("selection = %v, expected %v", saved.ActiveRelays, expectedSelection)
			}
			if stdout.Len() != 0 || strings.Contains(stderr.String(), "cli-access-key-canary") {
				t.Fatal("command exposed credentials or wrote to the capability stream")
			}
		})
	}
}

func TestRelayHelpCompletesBeforeOperation(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, operation := range []string{"add", "onboard", "cancel"} {
		for _, help := range []string{"-h", "-help", "--help"} {
			for _, args := range [][]string{
				{operation, help},
				{operation, relayURL, help},
				{operation, help, relayURL},
			} {
				t.Run(strings.Join(args, " "), func(t *testing.T) {
					var stdout, stderr bytes.Buffer
					// There is deliberately no engine: help must finish before
					// enrollment or cancellation can acquire external authority.
					app := &App{Stdout: &stdout, Stderr: &stderr}
					t.Cleanup(app.closeTerminalOutput)
					code := app.runRelay(t.Context(), args)
					if code != ExitOK || stdout.Len() != 0 || stderr.Len() == 0 {
						t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
					}
				})
			}
		}
	}
}

func TestRelaySetupOptionsAreInterleaved(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, operation := range []string{"add", "onboard"} {
		for _, args := range [][]string{
			{relayURL, "--name", "device", "--no-browser"},
			{"--name", "device", relayURL, "--no-browser"},
			{"--no-browser", "--name=device", relayURL},
		} {
			t.Run(operation+"/"+strings.Join(args, " "), func(t *testing.T) {
				app := &App{}
				command, outcome := app.parseRelaySetupRequest(operation, args)
				wantOperation := relaysetup.AddProfile
				if operation == "onboard" {
					wantOperation = relaysetup.AuthorizeDevice
				}
				if outcome != requestParseReady || command.request.URL != relayURL ||
					command.request.DeviceName != "device" || !command.noBrowser || command.request.Operation != wantOperation {
					t.Fatalf("outcome=%v command=%+v", outcome, command)
				}
			})
		}
	}

	app := &App{}
	command, outcome := app.parseRelaySetupRequest("add", []string{"--name", "--help", relayURL})
	if outcome != requestParseReady || command.request.DeviceName != "--help" {
		t.Fatalf("a flag value became a help request: outcome=%v command=%+v", outcome, command)
	}
}

func TestRelayArgumentErrorsCompleteBeforeOperation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add"}, "exactly one relay URL is required"},
		{[]string{"onboard", ""}, "exactly one relay URL is required"},
		{[]string{"cancel"}, "exactly one relay URL is required"},
		{[]string{"cancel", "https://relay.example", "extra"}, "exactly one relay URL is required"},
		{[]string{"add", "--name"}, "--name requires a value"},
		{[]string{"add", "--no-browser=maybe"}, `--no-browser requires a boolean value (true or false)`},
		{[]string{"onboard", "--unknown-flag"}, `unknown option "--unknown-flag"`},
		{[]string{"cancel", "--no-browser"}, `unknown option "--no-browser"`},
		{[]string{"add", "--h"}, `unknown option "--h"`},
		{[]string{"add", "--h=secret-canary"}, `unknown option "--h"`},
		{[]string{"add", "--help=false"}, `--help does not take a value`},
		{[]string{"onboard", "--help=secret-canary"}, `--help does not take a value`},
		{[]string{"cancel", "-h=secret-canary"}, `-h does not take a value`},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stderr bytes.Buffer
			app := &App{Stderr: &stderr}
			t.Cleanup(app.closeTerminalOutput)
			if code := app.runRelay(t.Context(), tc.args); code != ExitUsage || !strings.Contains(stderr.String(), tc.want) || strings.Contains(stderr.String(), "secret-canary") {
				t.Fatalf("exit=%d stderr=%q want=%q", code, stderr.String(), tc.want)
			}
		})
	}
}

func newRelayTestApp(t *testing.T, client *http.Client) (*App, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	var stdout, stderr bytes.Buffer
	setup := relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: store}}
	if client != nil {
		setup.HTTP, setup.PublicHTTP = client, client
	}
	app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: setup}}
	t.Cleanup(app.closeTerminalOutput)
	return app, &stdout, &stderr
}

func TestRelayCancelWithNothingPendingIsAUsageError(t *testing.T) {
	for _, address := range []string{"https://relay.example", "not a relay"} {
		t.Run(address, func(t *testing.T) {
			app, stdout, stderr := newRelayTestApp(t, nil)
			code := app.Run(t.Context(), []string{"relay", "cancel", address})
			if code != ExitUsage || stderr.Len() == 0 || stdout.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
			}
		})
	}
}

func TestInterruptedRelaySetupHintMatchesWhatWasSaved(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, scenario := range []string{"discovery", "approval"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			var cancelled atomic.Bool
			released := make(chan struct{})
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var response any
				switch {
				case request.URL.Path == "/.well-known/windshare" && scenario == "discovery",
					request.URL.Path == "/api/enrollments/claim":
					// Ctrl-C arrives while this request is outstanding. The client
					// may abandon the request without closing its connection, so the
					// test releases the handler before the server shuts down.
					interrupt()
					select {
					case <-request.Context().Done():
					case <-released:
					}
					return
				case request.URL.Path == "/.well-known/windshare":
					response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
				case request.URL.Path == "/api/enrollments":
					response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
						"verification_uri_complete": relayURL + "/?code=ABCD-EFGH",
						"expires_at":                time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
				case request.URL.Path == "/api/enrollments/cancel":
					cancelled.Store(true)
					response = map[string]bool{"ok": true}
				default:
					t.Error("unexpected setup endpoint", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(func() { close(released) })
			app, _, stderr := newRelayTestApp(t, server.Client())
			store := &interruptedRelayStore{Store: app.engineConfig.RelaySetup.Store, ctx: ctx}
			app.engineConfig.RelaySetup.Store = store
			if code := app.Run(ctx, []string{"relay", "add", relayURL, "--name", "CLI device", "--no-browser"}); code != ExitFailure {
				t.Fatalf("interrupted setup exit=%d stderr=%q", code, stderr.String())
			}
			if store.loadsAfterInterrupt.Load() != 0 {
				t.Fatal("interruption feedback reacquired configuration storage")
			}
			cancelCommand := "wind relay cancel " + relayURL
			if strings.Contains(stderr.String(), cancelCommand) != (scenario == "approval") {
				t.Fatalf("cancellation guidance does not match saved progress: %q", stderr.String())
			}
			if scenario != "approval" {
				return
			}
			// Explicit cancellation is a new operation with its own storage access.
			app.engineConfig.RelaySetup.Store = store.Store
			stderr.Reset()
			if code := app.Run(t.Context(), []string{"relay", "cancel", "relay.example:443"}); code != ExitUsage ||
				!strings.Contains(stderr.String(), relayconfig.ErrRelayURL.Error()) || cancelled.Load() {
				t.Fatalf("invalid cancel target: exit=%d cancelled=%v stderr=%q", code, cancelled.Load(), stderr.String())
			}
			stderr.Reset()
			if code := app.Run(t.Context(), []string{"relay", "cancel", relayURL}); code != ExitOK || !cancelled.Load() {
				t.Fatalf("following the hint: exit=%d cancelled=%v stderr=%q", code, cancelled.Load(), stderr.String())
			}
		})
	}
}

// The share status line names a relay by host:port, so users naturally retype
// that spelling. It cannot match a saved URL, and "relay is not saved" would
// wrongly suggest the relay is missing from the list.
func TestRelayPreferenceEditsRejectNonURLAddressesAsInvalidRelayURL(t *testing.T) {
	const saved = "http://127.0.0.1:8484"
	for _, action := range []string{"enable", "disable", "remove"} {
		for _, address := range []string{"127.0.0.1:8484", "relay.example"} {
			t.Run(action+" "+address, func(t *testing.T) {
				store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
				initial := relayconfig.Config{
					Profiles:     []relayprofile.Candidate{{PublicURL: saved}},
					ActiveRelays: []string{saved},
				}
				if err := store.Save(initial); err != nil {
					t.Fatal(err)
				}
				var stdout, stderr bytes.Buffer
				app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
					Store: relaysetup.FileStore{Settings: store},
				}}}
				t.Cleanup(app.closeTerminalOutput)
				code := app.Run(t.Context(), []string{"relay", action, address})
				want := "relay " + action + ": invalid relay URL: not an accepted relay address; use an absolute http, https, ws, or wss URL"
				if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), want) {
					t.Fatalf("exit=%d stdout=%q stderr=%q, want ExitUsage and prefix %q", code, stdout.String(), stderr.String(), want)
				}
				after, err := store.Load()
				if err != nil || len(after.Profiles) != 1 || !slices.Equal(after.ActiveRelays, []string{saved}) {
					t.Fatalf("saved config changed: %+v err=%v", after, err)
				}
			})
		}
	}
}

func TestRelayRemoveDeletesSavedProfileAndRejectsUnknownRelay(t *testing.T) {
	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	initial := relayconfig.Config{
		Profiles: []relayprofile.Candidate{
			{PublicURL: "https://one.example", AccessKey: "secret-one"},
			{PublicURL: "https://two.example"},
		},
		ActiveRelays: []string{"https://one.example", "https://two.example"},
	}
	if err := store.Save(initial); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
		Store: relaysetup.FileStore{Settings: store},
	}}}
	t.Cleanup(app.closeTerminalOutput)
	if code := app.Run(t.Context(), []string{"relay", "remove", "https://one.example"}); code != ExitOK {
		t.Fatalf("remove exit=%d stderr=%q", code, stderr.String())
	}
	if stdout.Len() != 0 || strings.Contains(stderr.String(), "secret-one") || !strings.Contains(stderr.String(), "https://two.example") {
		t.Fatalf("unexpected output: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].PublicURL != "https://two.example" || !slices.Equal(saved.ActiveRelays, []string{"https://two.example"}) {
		t.Fatalf("saved config = %+v err=%v", saved, err)
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "remove", "https://one.example"}); code != ExitUsage {
		t.Fatalf("removing missing relay exit=%d, want ExitUsage; stderr=%q", code, stderr.String())
	}
	if got := stderr.String(); got != "relay remove: relay is not saved\n" {
		t.Fatalf("removing missing relay stderr=%q", got)
	}
}

func TestRelayApprovalShowsServiceLoginWithoutAutoOpeningBrowser(t *testing.T) {
	const (
		relayURL   = "https://relay.example"
		approveURL = relayURL + "/?code=ABCD-EFGH"
		loginPage  = "https://accounts.example/device"
		invitation = "aW52aXRl"
	)
	for _, operation := range []string{"add", "onboard"} {
		for _, noBrowser := range []bool{false, true} {
			name := operation
			if noBrowser {
				name += "/no-browser"
			}
			t.Run(name, func(t *testing.T) {
				shown, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					var response any
					switch request.URL.Path {
					case "/.well-known/windshare":
						response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL,
							"console_url": relayURL, "account_login_page": loginPage}
					case "/api/enrollments":
						response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
							"verification_uri_complete": approveURL, "account_invitation": invitation,
							"expires_at": time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
					case "/api/enrollments/claim":
						// An already approved code may finish before optional DNS.
						// Simulate approval only after the user can choose sign-in.
						<-shown.Done()
						response = map[string]string{"credential_id": "credential", "access_key": "service-member-key"}
					case "/api/enrollments/installed":
						response = map[string]bool{"ok": true}
					default:
						t.Errorf("unexpected setup endpoint %s", request.URL.Path)
						writer.WriteHeader(http.StatusNotFound)
						return
					}
					if err := json.NewEncoder(writer).Encode(response); err != nil {
						t.Error(err)
					}
				}))
				app, stdout, stderr := newRelayTestApp(t, server.Client())
				app.Stderr = &cancelOnWriteBuffer{buf: stderr, cancel: func() {
					if strings.Contains(stderr.String(), loginPage+"#invite=") {
						cancel()
					}
				}}
				app.engineConfig.RelaySetup.LookupIP = func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
				}
				app.openBrowser = func(_ context.Context, target string) error {
					t.Errorf("service-login enrollment auto-opened browser for %q", target)
					return nil
				}
				args := []string{"relay", operation, relayURL, "--name", "CLI device"}
				if noBrowser {
					args = append(args, "--no-browser")
				}
				if code := app.Run(t.Context(), args); code != ExitOK {
					t.Fatalf("setup failed: exit=%d stderr=%q", code, stderr.String())
				}
				out := stderr.String()
				for _, want := range []string{
					"Sign in with accounts.example: " + loginPage + "#invite=" + invitation,
					approveURL,
					"Device code: ABCD-EFGH",
				} {
					if strings.Count(out, want) != 1 {
						t.Fatalf("expected %q exactly once:\n%s", want, out)
					}
				}
				if stdout.Len() != 0 || strings.Contains(out, "service-member-key") {
					t.Fatalf("unexpected stdout or leaked key: stdout=%q stderr=%q", stdout.String(), out)
				}
			})
		}
	}
}

func TestRelayOwnerOnlyApprovalOpensBrowserAndFallsBackOnError(t *testing.T) {
	const (
		relayURL   = "https://relay.example"
		approveURL = relayURL + "/?code=ABCD-EFGH"
	)
	for _, browserErr := range []error{nil, errors.New("no display")} {
		name := "opened"
		if browserErr != nil {
			name = "unavailable"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var response any
				switch request.URL.Path {
				case "/.well-known/windshare":
					response = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
				case "/api/enrollments":
					response = map[string]any{"enrollment_id": "enrollment", "user_code": "ABCD-EFGH",
						"verification_uri_complete": approveURL,
						"expires_at":                time.Now().Add(time.Minute).UnixMilli(), "interval_ms": 5000}
				case "/api/enrollments/claim":
					response = map[string]string{"credential_id": "credential", "access_key": "owner-key"}
				case "/api/enrollments/installed":
					response = map[string]bool{"ok": true}
				default:
					t.Errorf("unexpected setup endpoint %s", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			app, _, stderr := newRelayTestApp(t, server.Client())
			var opened []string
			app.openBrowser = func(_ context.Context, target string) error {
				opened = append(opened, target)
				return browserErr
			}
			if code := app.Run(t.Context(), []string{"relay", "onboard", relayURL, "--name", "CLI device"}); code != ExitOK {
				t.Fatalf("setup failed: exit=%d stderr=%q", code, stderr.String())
			}
			if !slices.Equal(opened, []string{approveURL}) {
				t.Fatalf("opened=%v, want [%s]", opened, approveURL)
			}
			out := stderr.String()
			if !strings.Contains(out, "Approve this device: "+approveURL) || !strings.Contains(out, "Device code: ABCD-EFGH") {
				t.Fatalf("missing owner approval prompt: %q", out)
			}
			const fallbackHint = "Open the approval URL on another device and confirm the code."
			if strings.Contains(out, fallbackHint) != (browserErr != nil) {
				t.Fatalf("fallback hint mismatch (browserErr=%v): %q", browserErr, out)
			}
		})
	}
}

func signedOpenNativeDescriptor(t *testing.T, baseURL string, now time.Time) map[string]any {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{41}, ed25519.SeedSize))
	pub := priv.Public().(ed25519.PublicKey)
	digest := sha256.Sum256(append([]byte("windshare/node-identity/v1\x00"), pub...))
	enc := base64.RawURLEncoding.EncodeToString
	wsEndpoint := "wss://" + strings.TrimPrefix(baseURL, "https://") + "/v2/ws"
	if rest, ok := strings.CutPrefix(baseURL, "http://"); ok {
		wsEndpoint = "ws://" + rest + "/v2/ws"
	}
	payload, err := json.Marshal(map[string]any{
		"version":        2,
		"node_id":        enc(digest[:]),
		"node_key":       enc(pub),
		"relay_endpoint": wsEndpoint,
		"platform":       "native",
		"services":       map[string]bool{"relay": true, "stun": false},
		"stun":           []string{},
		"issued_at":      now.Unix(),
		"expires_at":     now.Add(5 * time.Minute).Unix(),
		"public_relay":   serviceauthority.RelayAnonymous,
		"console_url":    baseURL,
		"authority":      nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, append([]byte(serviceauthority.DescriptorDomain), payload...))
	return map[string]any{
		"version":    2,
		"descriptor": enc(payload),
		"signature":  enc(sig),
	}
}

func TestRelayAddAnonymousAndCommunityPreferences(t *testing.T) {
	// Flag guardrails: --anonymous is mutually exclusive with --access-key and disallowed on onboard.
	for _, args := range [][]string{
		{"add", "https://relay.example", "--anonymous", "--access-key", "secret"},
		{"onboard", "https://relay.example", "--anonymous"},
	} {
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr}
		t.Cleanup(app.closeTerminalOutput)
		if code := app.runRelay(t.Context(), args); code != ExitUsage {
			t.Fatalf("args %v exit=%d, want ExitUsage (stderr=%q)", args, code, stderr.String())
		}
	}

	// Direct --anonymous installation against a public native relay skips enrollment and saves a guest profile.
	const relayURL = "https://native.example"
	now := time.Now().UTC()
	descriptor := signedOpenNativeDescriptor(t, relayURL, now)
	var enrollments, cancellations atomic.Int32
	var interruptPending context.CancelFunc
	server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var resp any
		switch request.URL.Path {
		case "/.well-known/windshare":
			resp = descriptor
		case "/api/enrollments":
			enrollments.Add(1)
			resp = map[string]any{
				"enrollment_id": "pending-1", "user_code": "PAIR-1234",
				"verification_uri_complete": relayURL + "/?code=PAIR-1234",
				"expires_at":                now.Add(time.Minute).UnixMilli(), "interval_ms": 5000,
			}
		case "/api/enrollments/claim":
			if interruptPending != nil {
				interruptPending()
			}
			writer.WriteHeader(http.StatusBadRequest)
			resp = map[string]any{"error": "authorization_pending", "retry_after_ms": 5000}
		case "/api/enrollments/cancel":
			cancellations.Add(1)
			resp = map[string]bool{"ok": true}
		default:
			t.Errorf("unexpected endpoint %s", request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(writer).Encode(resp); err != nil {
			t.Error(err)
		}
	}))

	store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdout: &stdout, Stderr: &stderr,
		engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
			Store: relaysetup.FileStore{Settings: store},
			HTTP:  server.Client(), PublicHTTP: server.Client(),
			Now: func() time.Time { return now },
		}},
	}
	t.Cleanup(app.closeTerminalOutput)

	if code := app.Run(t.Context(), []string{"relay", "add", relayURL, "--anonymous"}); code != ExitOK {
		t.Fatalf("relay add --anonymous exit=%d stderr=%q", code, stderr.String())
	}
	if enrollments.Load() != 0 || stdout.Len() != 0 {
		t.Fatalf("direct --anonymous entered enrollment or wrote stdout: enrollments=%d stdout=%q", enrollments.Load(), stdout.String())
	}
	saved, err := store.Load()
	if err != nil || len(saved.Profiles) != 1 || saved.Profiles[0].AccessKey != "" || saved.Profiles[0].Role != "" || saved.Profiles[0].Node.Platform != "native" {
		t.Fatalf("saved guest profile = (%+v, %v)", saved.Profiles, err)
	}

	// Switching from an interrupted owner enrollment to --anonymous cancels the pending enrollment and commits guest access.
	pendingStore := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
	var pStdout, pStderr bytes.Buffer
	pendingApp := &App{
		Stdout: &pStdout, Stderr: &pStderr,
		engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
			Store: relaysetup.FileStore{Settings: pendingStore},
			HTTP:  server.Client(), PublicHTTP: server.Client(),
			Now: func() time.Time { return now },
		}},
	}
	t.Cleanup(pendingApp.closeTerminalOutput)

	ctx, cancel := context.WithCancel(t.Context())
	interruptPending = cancel
	if code := pendingApp.Run(ctx, []string{"relay", "add", relayURL, "--no-browser"}); code != ExitFailure {
		t.Fatalf("interrupted owner add exit=%d, want ExitFailure", code)
	}
	interruptPending = nil
	if code := pendingApp.Run(t.Context(), []string{"relay", "add", relayURL, "--anonymous"}); code != ExitOK {
		t.Fatalf("guest switch exit=%d stderr=%q", code, pStderr.String())
	}
	if cancellations.Load() != 1 || pStdout.Len() != 0 {
		t.Fatalf("guest switch cancellations=%d stdout=%q", cancellations.Load(), pStdout.String())
	}
	afterSwitch, err := (relaysetup.FileStore{Settings: pendingStore}).Load()
	if err != nil || afterSwitch.Pending != nil || len(afterSwitch.Profiles) != 1 || afterSwitch.Profiles[0].AccessKey != "" || afterSwitch.Profiles[0].Role != "" {
		t.Fatalf("state after guest switch = (%+v, %v)", afterSwitch, err)
	}

	// wind relay community off|on toggles persisted community_nodes preference and rejects invalid values.
	if code := app.Run(t.Context(), []string{"relay", "community", "off"}); code != ExitOK || stdout.Len() != 0 {
		t.Fatalf("relay community off exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if cfg, err := store.Load(); err != nil || cfg.CommunityEnabled() {
		t.Fatalf("community off did not persist: enabled=%v err=%v", cfg.CommunityEnabled(), err)
	}
	if code := app.Run(t.Context(), []string{"relay", "community", "on"}); code != ExitOK || stdout.Len() != 0 {
		t.Fatalf("relay community on exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if cfg, err := store.Load(); err != nil || !cfg.CommunityEnabled() {
		t.Fatalf("community on did not persist: enabled=%v err=%v", cfg.CommunityEnabled(), err)
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "community", "invalid"}); code != ExitUsage {
		t.Fatalf("relay community invalid exit=%d, want ExitUsage", code)
	}
	if got := stderr.String(); got != "relay community: choose on or off for community nodes\n" {
		t.Fatalf("relay community invalid stderr=%q", got)
	}
	if cfg, err := store.Load(); err != nil || !cfg.CommunityEnabled() {
		t.Fatalf("invalid community edit mutated config: enabled=%v err=%v", cfg.CommunityEnabled(), err)
	}

	// Selected mode hides Community nodes on `relay list` to avoid suggesting it is active,
	// but explicitly confirms updates made via `relay community <on|off>`.
	if code := app.Run(t.Context(), []string{"relay", "mode", "selected"}); code != ExitOK {
		t.Fatalf("relay mode selected exit=%d stderr=%q", code, stderr.String())
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "list"}); code != ExitOK {
		t.Fatalf("relay list in selected mode exit=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "Community nodes:") {
		t.Fatalf("selected-mode relay list printed Community nodes: %q", stderr.String())
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "community", "off"}); code != ExitOK {
		t.Fatalf("relay community off in selected mode exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Community nodes: disabled (applies in automatic mode)") {
		t.Fatalf("selected-mode community off missing confirmation: %q", stderr.String())
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "community", "on"}); code != ExitOK {
		t.Fatalf("relay community on in selected mode exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Community nodes: enabled (applies in automatic mode)") {
		t.Fatalf("selected-mode community on missing confirmation: %q", stderr.String())
	}
	// Re-adding an already disabled relay in selected mode keeps it disabled and
	// warns immediately with the saved relay's concrete enable command.
	if code := app.Run(t.Context(), []string{"relay", "disable", relayURL}); code != ExitOK {
		t.Fatalf("relay disable exit=%d stderr=%q", code, stderr.String())
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "add", relayURL, "--anonymous"}); code != ExitOK {
		t.Fatalf("re-add disabled relay exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Relay saved: "+relayURL+" (disabled)") ||
		!strings.Contains(stderr.String(), "wind relay enable "+relayURL) ||
		strings.Contains(stderr.String(), "wind relay add") {
		t.Fatalf("re-adding disabled relay in selected mode did not warn cleanly: %q", stderr.String())
	}
}

func TestRelayPreferencesWarnWhenSelectedModeHasNoEnabledRelay(t *testing.T) {
	const relayURL = "https://own.example"
	const secondRelayURL = "https://backup.example"
	app, _, stderr := newRelayTestApp(t, nil)
	store := app.engineConfig.RelaySetup.Store
	if _, err := store.Update(t.Context(), func(snapshot *relaysetup.Snapshot) error {
		snapshot.Config.Profiles = []relayprofile.Candidate{{PublicURL: relayURL}}
		snapshot.Config.ActiveRelays = []string{relayURL}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		args           []string
		mustContain    []string
		mustNotContain []string
	}{
		{
			args:           []string{"relay", "mode", "selected"},
			mustNotContain: []string{"shares cannot start in selected mode"},
		},
		{
			args:        []string{"relay", "disable", relayURL},
			mustContain: []string{"shares cannot start in selected mode", "wind relay enable " + relayURL, "wind relay add <url>", "wind relay mode automatic"},
		},
		{
			args:        []string{"relay", "list"},
			mustContain: []string{"shares cannot start in selected mode", "wind relay enable " + relayURL, "wind relay add <url>", "wind relay mode automatic"},
		},
		{
			args:           []string{"relay", "mode", "automatic"},
			mustNotContain: []string{"shares cannot start in selected mode"},
		},
		{
			args:        []string{"relay", "mode", "selected"},
			mustContain: []string{"shares cannot start in selected mode", "wind relay enable " + relayURL, "wind relay add <url>", "wind relay mode automatic"},
		},
		{
			args:           []string{"relay", "enable", relayURL},
			mustNotContain: []string{"shares cannot start in selected mode"},
		},
		{
			args:           []string{"relay", "remove", relayURL},
			mustContain:    []string{"shares cannot start in selected mode", "wind relay add <url>", "wind relay mode automatic"},
			mustNotContain: []string{"wind relay enable"},
		},
		{
			args:           []string{"relay", "list"},
			mustContain:    []string{"shares cannot start in selected mode", "wind relay add <url>", "wind relay mode automatic"},
			mustNotContain: []string{"wind relay enable"},
		},
	} {
		stderr.Reset()
		if code := app.Run(t.Context(), step.args); code != ExitOK {
			t.Fatalf("%v exit=%d stderr=%q", step.args, code, stderr.String())
		}
		output := stderr.String()
		for _, want := range step.mustContain {
			if !strings.Contains(output, want) {
				t.Errorf("%v stderr %q missing %q", step.args, output, want)
			}
		}
		for _, forbid := range step.mustNotContain {
			if strings.Contains(output, forbid) {
				t.Errorf("%v stderr %q unexpectedly contained %q", step.args, output, forbid)
			}
		}
	}

	// Multiple disabled saved relays use <url> because all saved addresses are listed above.
	if _, err := store.Update(t.Context(), func(snapshot *relaysetup.Snapshot) error {
		snapshot.Config.Profiles = []relayprofile.Candidate{{PublicURL: relayURL}, {PublicURL: secondRelayURL}}
		snapshot.Config.ActiveRelays = nil
		snapshot.Config.ConfiguredOnly = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"relay", "list"}); code != ExitOK {
		t.Fatalf("relay list(two disabled) exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "wind relay enable <url>") {
		t.Fatalf("two disabled relays should use <url> placeholder: %q", stderr.String())
	}
}

func TestRelayAddManualKeyRejectsReservedQueryAndDuplicateIdentityAsUsageError(t *testing.T) {
	app, _, stderr := newRelayTestApp(t, nil)
	store := app.engineConfig.RelaySetup.Store
	if _, err := store.Update(t.Context(), func(snapshot *relaysetup.Snapshot) error {
		snapshot.Config.Profiles = []relayprofile.Candidate{{PublicURL: "https://own.example?x=1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		url  string
		want string
	}{
		{name: "reserved share_id query", url: "https://own.example?share_id=1", want: "share_id"},
		{name: "duplicate relay identity", url: "https://own.example?x=2", want: "same relay identity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			stderr.Reset()
			code := app.Run(t.Context(), []string{"relay", "add", test.url, "--access-key", "wsak_test_key"})
			output := stderr.String()
			if code != ExitUsage {
				t.Fatalf("exit=%d, want ExitUsage; stderr=%q", code, output)
			}
			if !strings.Contains(output, test.want) || strings.Contains(output, "invalid sender relay candidate") || strings.Count(strings.TrimSpace(output), "\n") != 0 {
				t.Fatalf("stderr = %q, want single-line diagnostic containing %q", output, test.want)
			}
		})
	}
}

func TestRelaySetupFailureNamesTheOperationOnce(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, test := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"server 503", http.StatusServiceUnavailable, "", "relay setup: relay is temporarily unavailable (HTTP 503)\n"},
		{"server 502", http.StatusBadGateway, "<html>bad gateway</html>", "relay setup: relay is temporarily unavailable (HTTP 502)\n"},
		{"rate limited", http.StatusTooManyRequests, `{"error":"slow_down","retry_after_ms":5000}`, "relay setup: relay is rate-limiting setup requests; try again later\n"},
		{"credential capacity", http.StatusTooManyRequests, `{"error":"credential_capacity"}`, "relay setup: relay has reached its device credential limit\n"},
		{"coded refusal", http.StatusBadRequest, `{"error":"invalid_request"}`, "relay setup: relay reported invalid_request\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.status)
				_, _ = writer.Write([]byte(test.body))
			}))
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			var stdout, stderr bytes.Buffer
			app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
				Store: relaysetup.FileStore{Settings: store}, HTTP: server.Client(), PublicHTTP: server.Client(),
			}}}
			t.Cleanup(app.closeTerminalOutput)
			if code := app.Run(t.Context(), []string{"relay", "add", relayURL, "--no-browser"}); code != ExitFailure {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
			if stdout.Len() != 0 || stderr.String() != test.wantErr {
				t.Fatalf("stdout=%q stderr=%q, want stderr %q", stdout.String(), stderr.String(), test.wantErr)
			}
		})
	}
}

type failingHTTPClient struct{ err error }

func (client failingHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, client.err
}

func TestRelaySetupTransportFailuresDescribeTheCauseOnce(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}
	for _, test := range []struct {
		name    string
		url     string
		err     error
		wantErr string
	}{
		{"connection refused", "http://127.0.0.1:1", refused, "relay setup: relay refused the connection\n"},
		{"unreachable relay", "https://offline.example", errors.New("dial tcp 192.0.2.1:443: connect: network is unreachable"), "relay setup: could not reach relay\n"},
		{"dns lookup", "https://missing.example", &net.DNSError{Err: "no such host", Name: "missing.example"}, "relay setup: could not resolve relay host\n"},
		{"tls certificate", "https://selfsigned.example", x509.UnknownAuthorityError{}, "relay setup: relay TLS certificate could not be verified\n"},
		{"timeout", "https://slow.example", context.DeadlineExceeded, "relay setup: request to relay timed out\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			var stdout, stderr bytes.Buffer
			app := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
				Store: relaysetup.FileStore{Settings: store}, HTTP: failingHTTPClient{err: test.err},
			}}}
			t.Cleanup(app.closeTerminalOutput)
			if code := app.Run(t.Context(), []string{"relay", "add", test.url, "--no-browser"}); code != ExitFailure {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
			if stdout.Len() != 0 || stderr.String() != test.wantErr {
				t.Fatalf("stdout=%q stderr=%q, want stderr %q", stdout.String(), stderr.String(), test.wantErr)
			}
		})
	}
}

func TestRelayCancelFailureNamesCancelOnce(t *testing.T) {
	const relayURL = "https://relay.example"
	for _, test := range []struct {
		name       string
		cancelHTTP func() relaysetup.HTTPClient
		wantErr    string
	}{
		{
			name: "connection refused",
			cancelHTTP: func() relaysetup.HTTPClient {
				return failingHTTPClient{err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}}
			},
			wantErr: "console refused the connection",
		},
		{
			name: "unreachable relay",
			cancelHTTP: func() relaysetup.HTTPClient {
				return failingHTTPClient{err: errors.New("dial tcp 192.0.2.1:443: connect: network is unreachable")}
			},
			wantErr: "could not reach console",
		},
		{
			name: "server 503",
			cancelHTTP: func() relaysetup.HTTPClient {
				return httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					writer.WriteHeader(http.StatusServiceUnavailable)
				})).Client()
			},
			wantErr: "relay is temporarily unavailable (HTTP 503)",
		},
		{
			name: "coded refusal",
			cancelHTTP: func() relaysetup.HTTPClient {
				return httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					writer.WriteHeader(http.StatusBadRequest)
					_, _ = writer.Write([]byte(`{"error":"invalid_request"}`))
				})).Client()
			},
			wantErr: "relay reported invalid_request",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			ctx, cancel := context.WithCancel(t.Context())
			setupServer := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var resp any
				switch request.URL.Path {
				case "/.well-known/windshare":
					resp = map[string]any{"version": 1, "access": "restricted", "relay_url": relayURL, "console_url": relayURL}
				case "/api/enrollments":
					resp = map[string]any{
						"enrollment_id":             "pending-cancel",
						"user_code":                 "ABCD-EFGH",
						"verification_uri_complete": relayURL + "/?code=ABCD-EFGH",
						"expires_at":                now.Add(time.Minute).UnixMilli(),
						"interval_ms":               5000,
					}
				case "/api/enrollments/claim":
					resp = map[string]any{"credential_id": "device", "access_key": "installing-key"}
				case "/api/enrollments/installed":
					// Only a possibly activated credential makes remote failure actionable.
					cancel()
					writer.WriteHeader(http.StatusServiceUnavailable)
					return
				default:
					t.Errorf("unexpected endpoint %s", request.URL.Path)
					writer.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(writer).Encode(resp); err != nil {
					t.Error(err)
				}
			}))
			store := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
			var setupOut, setupErr bytes.Buffer
			setupApp := &App{Stdout: &setupOut, Stderr: &setupErr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
				Store: relaysetup.FileStore{Settings: store}, HTTP: setupServer.Client(), PublicHTTP: setupServer.Client(), Now: func() time.Time { return now },
			}}}
			t.Cleanup(setupApp.closeTerminalOutput)
			if code := setupApp.Run(ctx, []string{"relay", "add", relayURL, "--no-browser"}); code != ExitFailure {
				t.Fatalf("interrupted add exit=%d stderr=%q", code, setupErr.String())
			}

			var stdout, stderr bytes.Buffer
			cancelApp := &App{Stdout: &stdout, Stderr: &stderr, engineConfig: engine.Config{RelaySetup: relaysetup.Dependencies{
				Store: relaysetup.FileStore{Settings: store}, PublicHTTP: test.cancelHTTP(), Now: func() time.Time { return now },
			}}}
			t.Cleanup(cancelApp.closeTerminalOutput)
			if code := cancelApp.Run(t.Context(), []string{"relay", "cancel", relayURL}); code != ExitFailure {
				t.Fatalf("cancel exit=%d stderr=%q", code, stderr.String())
			}
			diagnostic := test.wantErr
			output := stderr.String()
			if stdout.Len() != 0 || strings.Count(output, "relay cancel: ") != 1 ||
				!strings.Contains(output, diagnostic) || !strings.Contains(output, "wind relay cancel "+relayURL) {
				t.Fatalf("stdout=%q stderr=%q, want one failure with %q and a retry command", stdout.String(), output, diagnostic)
			}
		})
	}
}

func TestRelayPreferenceFailuresNameTheAction(t *testing.T) {
	t.Run("validation failures", func(t *testing.T) {
		for _, tc := range []struct {
			args       []string
			wantPrefix string
		}{
			{[]string{"relay", "mode", "invalid"}, "relay mode: choose automatic or selected relay mode\n"},
			{[]string{"relay", "enable", "https://missing.example"}, "relay enable: relay is not saved\n"},
			{[]string{"relay", "disable", "https://missing.example"}, "relay disable: relay is not saved\n"},
			{[]string{"relay", "remove", "https://missing.example"}, "relay remove: relay is not saved\n"},
			{[]string{"relay", "community", "invalid"}, "relay community: choose on or off for community nodes\n"},
			{[]string{"relay", "frontend", "ftp://not-http.example"}, "relay frontend: invalid frontend URL:"},
		} {
			t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
				app, stdout, stderr := newRelayTestApp(t, nil)
				code := app.Run(t.Context(), tc.args)
				if code != ExitUsage || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), tc.wantPrefix) {
					t.Fatalf("exit=%d stdout=%q stderr=%q, want prefix %q", code, stdout.String(), stderr.String(), tc.wantPrefix)
				}
			})
		}
	})

	t.Run("unavailable storage", func(t *testing.T) {
		for _, args := range [][]string{
			{"relay", "list"},
			{"relay", "mode", "automatic"},
		} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				app := &App{Stdout: &stdout, Stderr: &stderr}
				t.Cleanup(app.closeTerminalOutput)
				code := app.Run(t.Context(), args)
				want := "relay " + args[1] + ": relay configuration storage is unavailable\n"
				if code != ExitFailure || stdout.Len() != 0 || stderr.String() != want {
					t.Fatalf("exit=%d stdout=%q stderr=%q, want %q", code, stdout.String(), stderr.String(), want)
				}
			})
		}
	})

	t.Run("default frontend resolution failure", func(t *testing.T) {
		app, stdout, stderr := newRelayTestApp(t, nil)
		app.loadNetwork = func() (*networkconfig.Config, error) {
			return nil, errors.New("network metadata unavailable")
		}
		code := app.Run(t.Context(), []string{"relay", "list"})
		const want = "relay list: network metadata unavailable\n"
		if code != ExitFailure || stdout.Len() != 0 || stderr.String() != want {
			t.Fatalf("exit=%d stdout=%q stderr=%q, want %q", code, stdout.String(), stderr.String(), want)
		}
	})
}
