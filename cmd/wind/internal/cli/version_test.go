package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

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
