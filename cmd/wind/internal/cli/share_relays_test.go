package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func TestShareLoadsSavedConfigurationAndOverridesChoicesIndependently(t *testing.T) {
	saved := relayconfig.Config{
		FrontURL:     "https://front.example/app",
		ActiveRelays: []string{"https://one.example", "https://two.example"},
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
		name   string
		config relayconfig.Config
		err    error
		args   []string
	}{
		{name: "invalid saved configuration", err: errors.New("private-error-token"), args: []string{"--front-url", "https://front.example", "--relay", "https://relay.example"}},
		{name: "invalid frontend override", args: []string{"--front-url", "wss://front.example", "--relay", "https://relay.example"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stdout, stderr := new(bytes.Buffer), new(bytes.Buffer)
			app := &App{Stdout: stdout, Stderr: stderr,
				loadShareConfig: func() (relayconfig.Config, error) { return test.config, test.err },
			}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest(append([]string{"root"}, test.args...)); outcome != requestParseUsageFailure {
				t.Fatal("incomplete configuration was accepted")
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
	if !strings.Contains(stderr.String(), `member "url" appears more than once in profiles[0]`) || strings.Contains(stderr.String(), "private-error-token") {
		t.Fatalf("share did not name only the repeated member: %q", stderr.String())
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

func TestShareConfigLoadFailuresNameTheConfiguredPath(t *testing.T) {
	// Reloads via WINDSHARE_CONFIG, which cannot be set on a parallel test.
	const leakedAccessKey = "wsak_test_access_key_must_not_appear"
	const capabilityKey = "capability-key"
	root := t.TempDir()
	missing := filepath.Join(root, "missing.json")
	hashDir := filepath.Join(root, "C#", "project#2")
	if err := os.MkdirAll(hashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hashMissing := filepath.Join(hashDir, "config.json")
	directory := filepath.Join(root, "config-dir")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	denied := filepath.Join(root, "denied.json")
	if err := os.WriteFile(denied, []byte(`{"profiles":[]}`), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(denied, 0o600) })
	corrupt := filepath.Join(root, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte(`{"profiles":[{"url":"https://a.example","access_key":"`+leakedAccessKey+`"}]} trailing junk`), 0o600); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(root, "oversized-300k.json")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("x", 300*1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	invalidBootstrap := filepath.Join(root, "invalid-bootstrap.json")
	if err := os.WriteFile(invalidBootstrap, []byte(`{"profiles":[],"bootstrap_nodes":["https://example.com/subpath"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	invalidFront := filepath.Join(root, "invalid-front.json")
	if err := os.WriteFile(invalidFront, []byte(`{"profiles":[],"front_url":"wss://front.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	pastedURL := "https://windshare.top/PB2dpB#" + capabilityKey
	genericHint := "cannot load sharing configuration; check windshare/config.json or WINDSHARE_CONFIG"

	for _, test := range []struct {
		name           string
		path           string
		want           []string
		absent         []string
		requireBlocked bool
	}{
		{
			name:   "missing explicit file",
			path:   missing,
			want:   []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", missing},
			absent: []string{genericHint},
		},
		{
			name:   "local path with hash stays intact",
			path:   hashMissing,
			want:   []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", hashMissing},
			absent: []string{"#<redacted>", genericHint},
		},
		{
			name:   "configured path is a directory",
			path:   directory,
			want:   []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", directory},
			absent: []string{genericHint},
		},
		{
			name:           "permission denied",
			path:           denied,
			want:           []string{"cannot load sharing configuration from WINDSHARE_CONFIG:", denied},
			absent:         []string{genericHint},
			requireBlocked: true,
		},
		{
			name: "invalid document",
			path: corrupt,
			want: []string{"invalid sharing configuration", corrupt, "(from WINDSHARE_CONFIG)"},
			absent: []string{
				leakedAccessKey,
				genericHint,
			},
		},
		{
			name:   "oversized document beyond statefile limit",
			path:   oversized,
			want:   []string{"invalid sharing configuration: exceeds maximum size of 64 KiB", oversized, "(from WINDSHARE_CONFIG)"},
			absent: []string{genericHint},
		},
		{
			name: "pasted share link URL redacts fragment",
			path: pastedURL,
			want: []string{"https://windshare.top/PB2dpB#<redacted>", "cannot load sharing configuration from WINDSHARE_CONFIG:"},
			absent: []string{
				capabilityKey,
				genericHint,
			},
		},
		{
			name:   "invalid bootstrap node keeps validator text and names file",
			path:   invalidBootstrap,
			want:   []string{"invalid sharing configuration: invalid bootstrap node", invalidBootstrap, "(from WINDSHARE_CONFIG)"},
			absent: []string{genericHint},
		},
		{
			name:   "invalid front_url keeps validator text and names file",
			path:   invalidFront,
			want:   []string{"invalid frontend URL", invalidFront, "(from WINDSHARE_CONFIG)"},
			absent: []string{genericHint},
		},
		{
			name:   "empty WINDSHARE_CONFIG",
			path:   "",
			want:   []string{"WINDSHARE_CONFIG is set but empty"},
			absent: []string{genericHint, leakedAccessKey},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.requireBlocked {
				if _, err := os.ReadFile(test.path); err == nil {
					t.Skipf("host does not deny read access on chmod 000 file %s", test.path)
				}
			}
			t.Setenv(relayconfig.PathEnvironment, test.path)
			stderr := new(bytes.Buffer)
			app := &App{
				Stdout:          new(bytes.Buffer),
				Stderr:          stderr,
				loadShareConfig: relayconfig.Load,
			}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest([]string{"root", "--relay", "https://relay.example", "--front-url", "https://front.example"}); outcome != requestParseUsageFailure {
				t.Fatalf("outcome=%v stderr=%q", outcome, stderr.String())
			}
			got := stderr.String()
			if !strings.HasPrefix(got, "share: ") {
				t.Fatalf("stderr=%q", got)
			}
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Errorf("stderr=%q does not contain %q", got, want)
				}
			}
			for _, absent := range test.absent {
				if strings.Contains(got, absent) {
					t.Errorf("stderr=%q leaked or used an unwanted diagnostic %q", got, absent)
				}
			}
			if strings.Contains(got, leakedAccessKey) || strings.Contains(got, "private-error-token") {
				t.Fatalf("stderr leaked a private token: %q", got)
			}
		})
	}
}

func TestShareDefaultCorruptConfigNamesPathWithoutMentioningEnvVar(t *testing.T) {
	configRoot := t.TempDir()
	t.Setenv("APPDATA", configRoot)
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	if runtime.GOOS == "darwin" {
		t.Setenv("HOME", configRoot)
	}
	t.Setenv(relayconfig.PathEnvironment, "")
	if err := os.Unsetenv(relayconfig.PathEnvironment); err != nil {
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
	if !strings.Contains(got, defaultPath) || strings.Contains(got, relayconfig.PathEnvironment) {
		t.Fatalf("default config error should name %q without mentioning %s: %q", defaultPath, relayconfig.PathEnvironment, got)
	}
}

func TestShareInjectedLoaderDoesNotReadAmbientEnvOnFailure(t *testing.T) {
	t.Setenv(relayconfig.PathEnvironment, "")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "bare ErrConfig", err: relayconfig.ErrConfig},
		{name: "arbitrary error", err: errors.New("private-error-token")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := new(bytes.Buffer)
			app := &App{
				Stdout:          new(bytes.Buffer),
				Stderr:          stderr,
				loadShareConfig: func() (relayconfig.Config, error) { return relayconfig.Config{}, tc.err },
			}
			t.Cleanup(app.closeTerminalOutput)
			if _, outcome := app.parseShareRequest([]string{"root", "--relay", "https://relay.example", "--front-url", "https://front.example"}); outcome != requestParseUsageFailure {
				t.Fatalf("outcome=%v stderr=%q", outcome, stderr.String())
			}
			got := stderr.String()
			if strings.Contains(got, "set but empty") || strings.Contains(got, "private-error-token") {
				t.Fatalf("injected failure read ambient env or leaked secret: %q", got)
			}
		})
	}
}

func TestSavedConfigurationFailureKeepsArbitraryErrorsOpaque(t *testing.T) {
	t.Parallel()
	got := savedConfigurationFailure(errors.New("private-error-token"))
	if strings.Contains(got, "private-error-token") || got == "" {
		t.Fatalf("opaque fallback leaked the cause: %q", got)
	}
	pathErr := savedConfigurationFailure(&os.PathError{Op: "open", Path: "/tmp/windshare-config.json", Err: os.ErrNotExist})
	if !strings.HasPrefix(pathErr, "cannot load sharing configuration: open /tmp/windshare-config.json: ") || !strings.Contains(pathErr, "does not exist") {
		t.Fatalf("path error lost its prefix, path, or cause: %q", pathErr)
	}
	localHash := savedConfigurationFailure(&os.PathError{Op: "open", Path: "/tmp/C#/windshare-config.json", Err: os.ErrNotExist})
	if !strings.Contains(localHash, "/tmp/C#/windshare-config.json") || strings.Contains(localHash, "#<redacted>") {
		t.Fatalf("local path containing '#' was corrupted: %q", localHash)
	}
	redacted := savedConfigurationFailure(&os.PathError{Op: "open", Path: "https://windshare.top/PB2dpB#capability-key", Err: os.ErrNotExist})
	if strings.Contains(redacted, "capability-key") || !strings.Contains(redacted, "https://windshare.top/PB2dpB#<redacted>") {
		t.Fatalf("URL fragment was not redacted: %q", redacted)
	}
	leakyPath := savedConfigurationFailure(&os.PathError{Op: "open", Path: "/tmp/windshare-config.json", Err: errors.New("private-error-token")})
	if strings.Contains(leakyPath, "private-error-token") || !strings.HasSuffix(leakyPath, ": failed") {
		t.Fatalf("non-filesystem path cause leaked or lost the fallback: %q", leakyPath)
	}
	wrappedSentinel := savedConfigurationFailure(&os.PathError{Op: "open", Path: "/tmp/windshare-config.json", Err: fmt.Errorf("%w: private-error-token", fs.ErrNotExist)})
	if strings.Contains(wrappedSentinel, "private-error-token") || !strings.Contains(wrappedSentinel, "does not exist") {
		t.Fatalf("wrapped filesystem sentinel leaked secret or lost cause: %q", wrappedSentinel)
	}
	wrappedConfig := savedConfigurationFailure(fmt.Errorf("%w: private-error-token", relayconfig.ErrConfig))
	if strings.Contains(wrappedConfig, "private-error-token") {
		t.Fatalf("arbitrary wrapper around ErrConfig leaked secret: %q", wrappedConfig)
	}
	rich := savedConfigurationFailure(relayconfig.ValidateBootstrapNodes(make([]string, relayconfig.MaximumBootstrapNodes+1)))
	if rich != "invalid sharing configuration: too many bootstrap nodes" {
		t.Fatalf("rich validator diagnostic discarded: %q", rich)
	}
}
