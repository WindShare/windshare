package cli

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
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
		{name: "windows comma and percent", path: `D:\a,b\100%`, windows: true, want: `"D:\a,b\100%"`},
		{name: "windows UNC", path: `\\server\share\dl`, windows: true, want: `\\server\share\dl`},
		{name: "control characters stay escaped", path: "/tmp/a\nb\x1b[2J", want: `"/tmp/a\nb\x1b[2J"`},
		{name: "windows control characters stay escaped", path: "C:\\a\x1b", windows: true, want: `"C:\a\x1b"`},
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
