package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/internal/buildinfo"
)

type failingWriter struct {
	err error
}

func (writer failingWriter) Write([]byte) (int, error) {
	return 0, writer.err
}

func TestVersionCommandsPrintFormattedIdentityToStdoutWithoutEngine(t *testing.T) {
	const sampleCommit = "0123456789abcdef0123456789abcdef01234567"
	releaseInfo, err := buildinfo.FromParts("v0.1.8", sampleCommit, false)
	if err != nil {
		t.Fatal(err)
	}
	cleanInfo, err := buildinfo.FromParts("", sampleCommit, false)
	if err != nil {
		t.Fatal(err)
	}
	dirtyInfo, err := buildinfo.FromParts("", sampleCommit, true)
	if err != nil {
		t.Fatal(err)
	}

	identities := []struct {
		name string
		info buildinfo.Info
		want string
	}{
		{name: "release", info: releaseInfo, want: "wind v0.1.8 (" + sampleCommit + ")\n"},
		{name: "clean-revision", info: cleanInfo, want: "wind " + sampleCommit + "\n"},
		{name: "dirty-revision", info: dirtyInfo, want: "wind " + sampleCommit + "-dirty\n"},
		{name: "unstamped", info: buildinfo.Info{}, want: "wind unstamped\n"},
	}

	for _, identity := range identities {
		for _, token := range []string{"--version", "-V", "-version", "version"} {
			t.Run(identity.name+"/"+token, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				app := &App{
					Stdout:    &stdout,
					Stderr:    &stderr,
					Stdin:     strings.NewReader(""),
					buildInfo: func() buildinfo.Info { return identity.info },
				}
				// Inject invalid engine config so any premature engine startup fails visibly.
				app.engineConfig.CleanupTimeout = -1
				code := app.Run(context.Background(), []string{token})
				app.closeTerminalOutput()
				if code != ExitOK || stdout.String() != identity.want || stderr.Len() != 0 {
					t.Fatalf("token=%q exit=%d stdout=%q want=%q stderr=%q", token, code, stdout.String(), identity.want, stderr.String())
				}
				if app.application != nil {
					t.Fatalf("token=%q unexpectedly initialized application engine", token)
				}
			})
		}
	}
}

func TestVersionDefaultBuildInfoAndOutputFailures(t *testing.T) {
	t.Run("default resolver", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		app := &App{Stdout: &stdout, Stderr: &stderr, Stdin: strings.NewReader("")}
		code := app.Run(context.Background(), []string{"--version"})
		app.closeTerminalOutput()
		if code != ExitOK || stderr.Len() != 0 || !strings.HasPrefix(stdout.String(), "wind ") || !strings.HasSuffix(stdout.String(), "\n") {
			t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})

	t.Run("nil stdout fails cleanly", func(t *testing.T) {
		var stderr bytes.Buffer
		app := &App{Stderr: &stderr, Stdin: strings.NewReader("")}
		code := app.Run(context.Background(), []string{"--version"})
		app.closeTerminalOutput()
		if code != ExitFailure || !strings.Contains(stderr.String(), "output writer is unavailable") {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("stdout write failure surfaces exit failure", func(t *testing.T) {
		var stderr bytes.Buffer
		app := &App{
			Stdout: failingWriter{err: errors.New("broken pipe")},
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
		}
		code := app.Run(context.Background(), []string{"--version"})
		app.closeTerminalOutput()
		if code != ExitFailure || !strings.Contains(stderr.String(), "broken pipe") {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
	})
}

func TestBuiltinNetworkLoadsLazilyOnlyWhenRequired(t *testing.T) {
	t.Run("help version and usage paths never resolve user config or network trust", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			args     []string
			wantCode int
		}{
			{name: "version flag", args: []string{"--version"}, wantCode: ExitOK},
			{name: "top-level help", args: []string{"--help"}, wantCode: ExitOK},
			{name: "no arguments", args: nil, wantCode: ExitUsage},
			{name: "subcommand help", args: []string{"share", "--help"}, wantCode: ExitOK},
			{name: "unknown command", args: []string{"not-a-command"}, wantCode: ExitUsage},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				loaded := false
				app := &App{
					Stdout: &stdout,
					Stderr: &stderr,
					Stdin:  strings.NewReader(""),
					loadNetwork: func() (*networkconfig.Config, error) {
						loaded = true
						return nil, errors.New("config dir unavailable")
					},
				}
				code := app.Run(context.Background(), tc.args)
				app.closeTerminalOutput()
				if code != tc.wantCode {
					t.Fatalf("args=%v exit=%d want=%d stderr=%q", tc.args, code, tc.wantCode, stderr.String())
				}
				if loaded {
					t.Fatalf("args=%v unexpectedly loaded builtin network", tc.args)
				}
			})
		}
	})

	t.Run("engine commands surface lazy network load failure", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout: &stdout,
			Stderr: &stderr,
			Stdin:  strings.NewReader(""),
			loadNetwork: func() (*networkconfig.Config, error) {
				return nil, errors.New("config dir unavailable")
			},
		}
		code := app.Run(context.Background(), []string{"account", "status"})
		app.closeTerminalOutput()
		if code != ExitFailure || !strings.Contains(stderr.String(), "config dir unavailable") {
			t.Fatalf("exit=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("defaultFrontend caches lazy network resolution and propagates error", func(t *testing.T) {
		var calls int
		app := &App{
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
			Stdin:  strings.NewReader(""),
			loadNetwork: func() (*networkconfig.Config, error) {
				calls++
				return &networkconfig.Config{LinkHost: "https://ws.example"}, nil
			},
		}
		host, err := app.defaultFrontend()
		if err != nil || host != "https://ws.example" {
			t.Fatalf("defaultFrontend() = %q, %v", host, err)
		}
		if host2, err2 := app.defaultFrontend(); err2 != nil || host2 != "https://ws.example" || calls != 1 {
			t.Fatalf("second defaultFrontend() = %q, %v (calls=%d)", host2, err2, calls)
		}
		if app.engineConfig.Network == nil || app.engineConfig.Network.CommunityPaused == nil {
			t.Fatal("ensureNetwork did not attach CommunityPaused handler")
		}

		failingApp := &App{
			loadNetwork: func() (*networkconfig.Config, error) {
				return nil, errors.New("manifest unreadable")
			},
		}
		if _, err := failingApp.defaultFrontend(); err == nil || !strings.Contains(err.Error(), "manifest unreadable") {
			t.Fatalf("failing defaultFrontend() err = %v", err)
		}
	})

	t.Run("empty WINDSHARE_CONFIG_FILE keeps version runnable and fails account with ExitUsage", func(t *testing.T) {
		t.Setenv(relayconfig.ConfigFileEnvironment, "")
		var stdout, stderr bytes.Buffer
		app := &App{
			Stdout:      &stdout,
			Stderr:      &stderr,
			Stdin:       strings.NewReader(""),
			loadNetwork: loadBuiltinNetwork,
		}
		// Inject invalid engine config so any engine startup fails visibly.
		app.engineConfig.CleanupTimeout = -1
		if code := app.Run(context.Background(), []string{"--version"}); code != ExitOK || stderr.Len() != 0 {
			app.closeTerminalOutput()
			t.Fatalf("version exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := app.Run(context.Background(), []string{"account", "status"}); code != ExitUsage || !strings.Contains(stderr.String(), relayconfig.ConfigFileEnvironment+" is set but empty") {
			app.closeTerminalOutput()
			t.Fatalf("account status exit=%d stderr=%q", code, stderr.String())
		}
		if app.application != nil {
			app.closeTerminalOutput()
			t.Fatal("account status unexpectedly initialized application engine")
		}
		app.closeTerminalOutput()
	})
}
