package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/builtinnetwork"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestShareLoadsSavedConfigurationAndOverridesChoicesIndependently(t *testing.T) {
	saved := relayconfig.Config{
		FrontURL:       "https://front.example/app",
		SelectionOrder: []string{"https://one.example", "https://two.example"},
		Profiles: []relayprofile.Candidate{
			{PublicURL: "https://one.example", AccessKey: "one-private-token"},
			{PublicURL: "https://two.example", AccessKey: "two-private-token"},
		},
	}
	app := testApp("")
	app.loadShareConfig = func() (relayconfig.Config, error) { return saved, nil }
	t.Cleanup(app.closeTerminalOutput)
	for _, test := range []struct {
		name   string
		args   []string
		front  string
		relays []relayprofile.Candidate
	}{
		{"saved", nil, saved.FrontURL, saved.Profiles},
		{"frontend override", []string{"--front-url", "https://another.example"}, "https://another.example", saved.Profiles},
		{"relay override", []string{"--relay", "wss://TWO.example:443/"}, saved.FrontURL, []relayprofile.Candidate{{PublicURL: "wss://TWO.example:443/", AccessKey: "two-private-token"}}},
		{"both overrides", []string{"--front-url", "http://localhost:38384", "--relay", "http://localhost:38384"}, "http://localhost:38384", []relayprofile.Candidate{{PublicURL: "http://localhost:38384"}}},
		{"overrides are transient", nil, saved.FrontURL, saved.Profiles},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, outcome := app.parseShareRequest(append([]string{"root"}, test.args...))
			if outcome != requestParseReady || !reflect.DeepEqual(request.relayIntent.Candidates(), test.relays) || request.link.frontURL != test.front {
				t.Fatalf("selection changed: outcome=%v frontend=%q", outcome, request.link.frontURL)
			}
		})
	}
	if _, outcome := app.parseShareRequest([]string{"root", "--front-url", ""}); outcome != requestParseUsageFailure {
		t.Fatal("empty explicit frontend silently used the saved value")
	}
}

func TestShareConfigurationFailuresDoNotFallBackToLocalhost(t *testing.T) {
	for _, test := range []struct {
		name        string
		config      relayconfig.Config
		err         error
		args        []string
		wantOutcome requestParseOutcome
	}{
		{name: "opaque storage failure", err: errors.New("private-error-token"), args: []string{"--front-url", "https://front.example", "--relay", "https://relay.example"}, wantOutcome: requestParseInternalFailure},
		{name: "invalid frontend override", args: []string{"--front-url", "wss://front.example", "--relay", "https://relay.example"}, wantOutcome: requestParseUsageFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr,
				loadShareConfig: func() (relayconfig.Config, error) { return test.config, test.err },
			}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest(append([]string{"root"}, test.args...)); outcome != test.wantOutcome {
				t.Fatalf("outcome=%v, want %v", outcome, test.wantOutcome)
			}
			if stderr.Len() == 0 || bytes.Contains(stderr.Bytes(), []byte("private-error-token")) || stdout.Len() != 0 {
				t.Fatal("configuration failure exposed private input or a capability")
			}
		})
	}
}

func TestShareNamesRepeatedMemberInSavedConfiguration(t *testing.T) {
	stderr := new(bytes.Buffer)
	app := &App{Stdout: new(bytes.Buffer), Stderr: stderr, loadShareConfig: func() (relayconfig.Config, error) {
		return relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"https://a.example","access_key":"private-error-token","url":"https://b.example"}]}`))
	}}
	t.Cleanup(app.closeTerminalOutput)
	if _, outcome := app.parseShareRequest([]string{"root", "--front-url", "https://front.example"}); outcome != requestParseUsageFailure {
		t.Fatal("configuration with a repeated member was accepted")
	}
	if !strings.Contains(stderr.String(), `member "url" appears more than once in profiles[0]`) ||
		!strings.Contains(stderr.String(), "wind config import <file>") ||
		strings.Contains(stderr.String(), "private-error-token") {
		t.Fatalf("share did not report repeated member safely: %q", stderr.String())
	}
}

func TestShareReportsNumericHostAndSavedFieldBeforeStartingWork(t *testing.T) {
	for _, saved := range []bool{false, true} {
		stderr := new(bytes.Buffer)
		app := &App{Stdout: new(bytes.Buffer), Stderr: stderr}
		t.Cleanup(app.closeTerminalOutput)
		args := []string{"root", "--relay", "https://relay.123"}
		if saved {
			app.loadShareConfig = func() (relayconfig.Config, error) {
				return relayconfig.Decode(strings.NewReader(`{"profiles":[{"url":"https://good.example"},{"url":"https://relay.123"}],"active_relays":["https://good.example"]}`))
			}
			args = []string{"root", "--relay", "https://other.example"}
		}
		if _, outcome := app.parseShareRequest(args); outcome != requestParseUsageFailure || app.application != nil {
			t.Fatal("invalid address reached a sharing workflow")
		}
		details := []string{"relay.123", "canonical IP address"}
		if saved {
			details = append(details, "profiles[1].url")
		}
		for _, detail := range details {
			if !strings.Contains(stderr.String(), detail) {
				t.Errorf("share lost repair detail %q: %s", detail, stderr.String())
			}
		}
	}
}

func TestShareRelayConfigurationIsPluralBoundedAndDeduplicated(t *testing.T) {
	app := testApp("")
	t.Cleanup(app.closeTerminalOutput)
	request, outcome := app.parseShareRequest([]string{"root", "--front-url", "https://front.example", "--relay", "https://a.example", "--relay", "https://b.example", "--relay", "https://a.example"})
	if outcome != requestParseReady || !reflect.DeepEqual(request.relayIntent.Candidates(), []relayprofile.Candidate{{PublicURL: "https://a.example"}, {PublicURL: "https://b.example"}}) {
		t.Fatalf("relays=%v outcome=%v", request.relayIntent.Candidates(), outcome)
	}
	args := []string{"root", "--front-url", "https://front.example"}
	for index := range relayprofile.MaximumEndpoints + 1 {
		args = append(args, "--relay", fmt.Sprintf("https://relay-%d.example", index))
	}
	if _, outcome = app.parseShareRequest(args); outcome != requestParseUsageFailure {
		t.Fatal("unbounded relay configuration accepted")
	}
}

func TestShareAndRelaySurfaceStructuredConfigDiagnosticsAndExitCodes(t *testing.T) {
	const leakedAccessKey = "wsak_test_access_key_must_not_appear"
	root := t.TempDir()
	missing := filepath.Join(root, "missing.json")
	corrupt := filepath.Join(root, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte(`{"profiles":[{"url":"https://a.example","access_key":"`+leakedAccessKey+`"}]} trailing`), 0o600); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(root, "oversized-300k.json")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("x", 300*1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(root, "config-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		env         string
		wantOutcome requestParseOutcome
		want        []string
	}{
		{
			name:        "missing explicit file",
			env:         missing,
			wantOutcome: requestParseUsageFailure,
			want:        []string{"share: cannot load sharing configuration from " + relayconfig.ConfigFileEnvironment + ":", missing},
		},
		{
			name:        "corrupt explicit file",
			env:         corrupt,
			wantOutcome: requestParseUsageFailure,
			want:        []string{"share: invalid sharing configuration; edit " + corrupt + " (from " + relayconfig.ConfigFileEnvironment + ") and retry"},
		},
		{
			name:        "oversized explicit file",
			env:         oversized,
			wantOutcome: requestParseUsageFailure,
			want:        []string{"share: invalid sharing configuration: exceeds maximum size of 64 KiB", oversized, "(from " + relayconfig.ConfigFileEnvironment + ")"},
		},
		{
			name:        "directory path is storage failure",
			env:         dirPath,
			wantOutcome: requestParseInternalFailure,
			want:        []string{"share: cannot load sharing configuration from " + relayconfig.ConfigFileEnvironment + ":", dirPath, "path must be a regular file"},
		},
		{
			name:        "empty env var",
			env:         "",
			wantOutcome: requestParseUsageFailure,
			want:        []string{"share: " + relayconfig.ConfigFileEnvironment + " is set but empty"},
		},
	} {
		t.Run("share/"+tc.name, func(t *testing.T) {
			t.Setenv(relayconfig.ConfigFileEnvironment, tc.env)
			stderr := new(bytes.Buffer)
			app := &App{Stdout: new(bytes.Buffer), Stderr: stderr, loadShareConfig: relayconfig.Load}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest([]string{"root", "--relay", "https://relay.example", "--front-url", "https://front.example"}); outcome != tc.wantOutcome {
				t.Fatalf("outcome=%v, want %v; stderr=%q", outcome, tc.wantOutcome, stderr.String())
			}
			got := stderr.String()
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("stderr=%q missing %q", got, want)
				}
			}
			if strings.Contains(got, leakedAccessKey) {
				t.Fatalf("stderr leaked access key: %q", got)
			}
		})
	}

	t.Run("relay list aligns usage vs storage exit codes and preserves env origin", func(t *testing.T) {
		t.Setenv(relayconfig.ConfigFileEnvironment, corrupt)
		stderr := new(bytes.Buffer)
		app := &App{
			Stdout: new(bytes.Buffer),
			Stderr: stderr,
			engineConfig: engine.Config{
				RelaySetup: relaysetup.Dependencies{Store: relaysetup.FileStore{Settings: relayconfig.FileStore{}}},
			},
		}
		t.Cleanup(app.closeTerminalOutput)
		if code := app.Run(context.Background(), []string{"relay", "list"}); code != ExitUsage {
			t.Fatalf("relay list(corrupt) exit=%d, want ExitUsage; stderr=%q", code, stderr.String())
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay list: ") || !strings.Contains(got, corrupt) || !strings.Contains(got, relayconfig.ConfigFileEnvironment) || strings.Contains(got, leakedAccessKey) {
			t.Fatalf("relay list(corrupt) stderr=%q", got)
		}

		t.Setenv(relayconfig.ConfigFileEnvironment, dirPath)
		stderr.Reset()
		if code := app.Run(context.Background(), []string{"relay", "list"}); code != ExitFailure {
			t.Fatalf("relay list(dir) exit=%d, want ExitFailure; stderr=%q", code, stderr.String())
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay list: ") || !strings.Contains(got, "path must be a regular file") || !strings.Contains(got, relayconfig.ConfigFileEnvironment) {
			t.Fatalf("relay list(dir) stderr=%q", got)
		}

		t.Setenv(relayconfig.ConfigFileEnvironment, "")
		stderr.Reset()
		if code := app.Run(context.Background(), []string{"relay", "list"}); code != ExitUsage {
			t.Fatalf("relay list(empty env) exit=%d, want ExitUsage; stderr=%q", code, stderr.String())
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay list: ") || !strings.Contains(got, relayconfig.ConfigFileEnvironment+" is set but empty") {
			t.Fatalf("relay list(empty env) stderr=%q", got)
		}
	})

	t.Run("account rejects empty WINDSHARE_CONFIG_FILE instead of using MemoryStore", func(t *testing.T) {
		network, err := builtinnetwork.ConfigWithUnavailableSettings(relayconfig.ErrEmptyConfigFileEnv)
		if err != nil {
			t.Fatal(err)
		}
		stderr := new(bytes.Buffer)
		app := &App{
			Stdout:       new(bytes.Buffer),
			Stderr:       stderr,
			engineConfig: engine.Config{Network: network, CleanupTimeout: -1},
		}
		t.Cleanup(app.closeTerminalOutput)
		if code := app.Run(context.Background(), []string{"account", "--help"}); code != ExitOK {
			t.Fatalf("account --help exit=%d, want ExitOK; stderr=%q", code, stderr.String())
		}
		stderr.Reset()
		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitUsage {
			t.Fatalf("account status(empty env) exit=%d, want ExitUsage; stderr=%q", code, stderr.String())
		}
		if got := stderr.String(); !strings.Contains(got, relayconfig.ConfigFileEnvironment+" is set but empty") {
			t.Fatalf("account status(empty env) stderr=%q", got)
		}
		if app.application != nil {
			t.Fatal("account status(empty env) unexpectedly initialized application engine")
		}
	})

	t.Run("relay failure exit codes distinguish user preference mistakes from server identity changes", func(t *testing.T) {
		stderr := new(bytes.Buffer)
		app := &App{Stdout: new(bytes.Buffer), Stderr: stderr}
		t.Cleanup(app.closeTerminalOutput)
		if code := app.writeRelaySetupFailure(relayconfig.ErrRelayIdentityChanged); code != ExitFailure {
			t.Fatalf("ErrRelayIdentityChanged exit=%d, want ExitFailure", code)
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay setup: ") {
			t.Fatalf("ErrRelayIdentityChanged stderr=%q, want relay setup prefix", got)
		}
		stderr.Reset()
		if code := app.writeRelaySetupFailure(relayconfig.ErrProfileLimitReached); code != ExitFailure {
			t.Fatalf("ErrProfileLimitReached exit=%d, want ExitFailure", code)
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay setup: ") {
			t.Fatalf("ErrProfileLimitReached stderr=%q, want relay setup prefix", got)
		}
		stderr.Reset()
		if code := app.writeRelayPreferenceFailure("mode", relayconfig.ErrInvalidPreference); code != ExitUsage {
			t.Fatalf("ErrInvalidPreference exit=%d, want ExitUsage", code)
		}
		if got := stderr.String(); !strings.HasPrefix(got, "relay mode: ") {
			t.Fatalf("ErrInvalidPreference stderr=%q, want relay mode prefix", got)
		}
	})
}

func TestShareDefaultCorruptConfigNamesPathWithoutMentioningEnvVar(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("APPDATA", configRoot)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", configRoot)
	}
	t.Setenv(relayconfig.ConfigFileEnvironment, "")
	if err := os.Unsetenv(relayconfig.ConfigFileEnvironment); err != nil {
		t.Fatal(err)
	}
	defaultPath, err := relayconfig.Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(defaultPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr := new(bytes.Buffer)
	app := &App{Stdout: new(bytes.Buffer), Stderr: stderr, loadShareConfig: relayconfig.Load}
	t.Cleanup(app.closeTerminalOutput)
	if _, outcome := app.parseShareRequest([]string{"root", "--relay", "https://relay.example", "--front-url", "https://front.example"}); outcome != requestParseUsageFailure {
		t.Fatalf("outcome=%v stderr=%q", outcome, stderr.String())
	}
	got := stderr.String()
	if !strings.Contains(got, defaultPath) || strings.Contains(got, relayconfig.ConfigFileEnvironment) {
		t.Fatalf("default config error should name %q without mentioning %s: %q", defaultPath, relayconfig.ConfigFileEnvironment, got)
	}
}

func TestShareInjectedLoaderDoesNotReadAmbientEnvOrLeakSecrets(t *testing.T) {
	t.Setenv(relayconfig.ConfigFileEnvironment, "")
	for _, tc := range []struct {
		name        string
		err         error
		wantOutcome requestParseOutcome
	}{
		{name: "bare ErrConfig", err: relayconfig.ErrConfig, wantOutcome: requestParseUsageFailure},
		{name: "wrapped ErrFrontURL", err: fmt.Errorf("%w: private-error-token", relayconfig.ErrFrontURL), wantOutcome: requestParseUsageFailure},
		{name: "arbitrary error", err: errors.New("private-error-token"), wantOutcome: requestParseInternalFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := new(bytes.Buffer)
			app := &App{
				Stdout:          new(bytes.Buffer),
				Stderr:          stderr,
				loadShareConfig: func() (relayconfig.Config, error) { return relayconfig.Config{}, tc.err },
			}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest([]string{"root", "--relay", "https://relay.example", "--front-url", "https://front.example"}); outcome != tc.wantOutcome {
				t.Fatalf("outcome=%v, want %v; stderr=%q", outcome, tc.wantOutcome, stderr.String())
			}
			got := stderr.String()
			if strings.Contains(got, "set but empty") || strings.Contains(got, "private-error-token") {
				t.Fatalf("injected failure read ambient env or leaked secret: %q", got)
			}
		})
	}
}
