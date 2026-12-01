package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

func TestCommandLinePathPastesAsOneShellArgument(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		windows bool
		want    string
	}{
		{name: "empty keeps placeholder", path: "", want: "<original-directory>"},
		{name: "plain posix", path: "/home/me/Downloads/v1.2_final-x+y:z", want: "/home/me/Downloads/v1.2_final-x+y:z"},
		{name: "posix space", path: "/home/me/My Downloads", want: "'/home/me/My Downloads'"},
		{name: "posix quote and metacharacters", path: "/tmp/it's $HOME;`x`&<y>|*?!", want: `'/tmp/it'\''s $HOME;` + "`x`" + `&<y>|*?!'`},
		{name: "posix non-ascii", path: "/tmp/下载", want: "'/tmp/下载'"},
		{name: "posix backslash", path: `/tmp/a\b`, want: `'/tmp/a\b'`},
		{name: "plain windows", path: `C:\Users\me\Downloads`, windows: true, want: `C:\Users\me\Downloads`},
		{name: "windows space", path: `C:\Users\me\My Downloads`, windows: true, want: `"C:\Users\me\My Downloads"`},
		{name: "windows comma", path: `D:\a,b\dl`, windows: true, want: `"D:\a,b\dl"`},
		{name: "windows UNC", path: `\\server\share\dl`, windows: true, want: `\\server\share\dl`},
		{name: "windows drive root", path: `C:\`, windows: true, want: `C:\`},
		{name: "control characters keep placeholder", path: "/tmp/a\nb\x1b[2J", want: "<original-directory>"},
		{name: "control character with substitution keeps placeholder", path: "/tmp/a\x01$(touch PWNED)", want: "<original-directory>"},
		{name: "control character with double quote keeps placeholder", path: "/tmp/a\x01\"$(x)\"", want: "<original-directory>"},
		{name: "windows control characters keep placeholder", path: "C:\\a\x1b", windows: true, want: "<original-directory>"},
		{name: "windows dollar keeps placeholder", path: `C:\$Recycle.Bin\dl`, windows: true, want: "<original-directory>"},
		{name: "windows subexpression keeps placeholder", path: `C:\a $(calc)`, windows: true, want: "<original-directory>"},
		{name: "windows backtick keeps placeholder", path: "C:\\a`b", windows: true, want: "<original-directory>"},
		{name: "windows percent keeps placeholder", path: `D:\100%\dl`, windows: true, want: "<original-directory>"},
		{name: "windows double quote keeps placeholder", path: `C:\a"b`, windows: true, want: "<original-directory>"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := commandLinePath(test.path, test.windows); got != test.want {
				t.Fatalf("commandLinePath(%q, %v) = %s, want %s", test.path, test.windows, got, test.want)
			}
		})
	}
}

// A POSIX shell must hand the quoted text back as exactly the original path.
func TestCommandLinePathRoundTripsThroughPOSIXShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell quoting")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no POSIX shell")
	}
	for _, path := range []string{
		"/home/me/Downloads", "/home/me/My Downloads", "/tmp/it's $HOME;`x`&<y>|*?!", "/tmp/'''", `/tmp/a\b`, "/tmp/下载 文件", "/tmp/~user/{a,b}/[c]#d",
	} {
		quoted := commandLinePath(path, false)
		output, err := exec.CommandContext(context.Background(), shell, "-c", "printf %s "+quoted).Output()
		if err != nil || string(output) != path {
			t.Fatalf("sh received %q (err=%v) for %s, want %q", output, err, quoted, path)
		}
	}
}

// Nothing a printed command contains may run when pasted: the shell must
// receive either the exact path or the inert placeholder, never side effects.
func TestCommandLinePathNeverExecutesWhenPasted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell quoting")
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no POSIX shell")
	}
	witness := filepath.Join(t.TempDir(), "PWNED")
	for _, path := range []string{
		"/tmp/a\x01$(touch " + witness + ")",
		"/tmp/a\x01`touch " + witness + "`",
		"/tmp/a\x01\"$(touch " + witness + ")\"",
		"/tmp/a\n$(touch " + witness + ")",
		"/tmp/$(touch " + witness + ")",
		"/tmp/`touch " + witness + "`",
		"/tmp/x'$(touch " + witness + ")'",
	} {
		quoted := commandLinePath(path, false)
		// Paste it the way a user would: as an argument on a command line.
		command := "printf %s " + quoted
		if quoted == unknownOutputDirectory {
			command = "true " + quoted // a redirection from a missing file: fails, runs nothing
		}
		_ = exec.CommandContext(context.Background(), shell, "-c", command).Run()
		if _, statErr := os.Stat(witness); statErr == nil {
			t.Fatalf("pasting %s for %q executed a command", quoted, path)
		}
		if quoted != unknownOutputDirectory && (strings.Contains(quoted, `"`) || !strings.HasPrefix(quoted, "'")) {
			t.Fatalf("commandLinePath(%q) = %s is neither single-quoted nor the placeholder", path, quoted)
		}
	}
}

func TestReceiveRecoveryCommandsNameTheOutputDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("expectations use POSIX quoting")
	}
	const directory = "/home/me/My Downloads"
	t.Run("paused download offers a runnable resume retry", func(t *testing.T) {
		job := sourceDriftJob(t)
		job.Outcome = transfer.DirectTreeOutcomePaused
		job.TerminationCause, job.TerminationInterruption = context.Canceled, transfer.TransferInterruptionCanceled
		job.Progress.DiscoveredFiles++
		job.Progress.FileOutcomes.PausedFiles++
		_, output, operation := reportSourceDriftAt(t, job, context.Canceled, engine.ReceiveRetentionCheckpoints, directory)
		assertContainsAndExcludes(t, output, []string{
			fmt.Sprintf("Retry with wind resume retry -o '%s' --operation %x and the same link and selection.", directory, operation.Bytes()),
		}, []string{"<original-directory>"})
	})
	t.Run("retained cleanup names list and discard targets", func(t *testing.T) {
		_, output, operation := reportSourceDriftAt(t, sourceDriftJob(t), nil, engine.ReceiveRetentionCheckpoints, directory)
		assertContainsAndExcludes(t, output, []string{
			fmt.Sprintf("Look for operation ID %x in wind resume list -o '%s'.", operation.Bytes(), directory),
			fmt.Sprintf("run wind resume discard -o '%s' --item <N> in an interactive terminal.", directory),
		}, []string{"<original-directory>"})
	})
}
