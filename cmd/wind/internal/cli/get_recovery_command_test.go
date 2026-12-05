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

func TestFormatShellPathPastesAsOneShellArgument(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		windows bool
		want    string
		wantOK  bool
	}{
		{name: "empty keeps placeholder", path: "", want: outputDirectoryPlaceholder},
		{name: "plain posix", path: "/home/me/Downloads/v1.2_final-x+y:z", want: "/home/me/Downloads/v1.2_final-x+y:z", wantOK: true},
		{name: "posix space", path: "/home/me/My Downloads", want: "'/home/me/My Downloads'", wantOK: true},
		{name: "posix quote and metacharacters", path: "/tmp/it's $HOME;`x`&<y>|*?!", want: `'/tmp/it'\''s $HOME;` + "`x`" + `&<y>|*?!'`, wantOK: true},
		{name: "posix non-ascii", path: "/tmp/下载", want: "'/tmp/下载'", wantOK: true},
		{name: "posix subdivision flag emoji", path: "/tmp/🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f", want: "'/tmp/🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f'", wantOK: true},
		{name: "posix backslash", path: `/tmp/a\b`, want: `'/tmp/a\b'`, wantOK: true},
		{name: "plain windows", path: `C:\Users\me\Downloads`, windows: true, want: `C:\Users\me\Downloads`, wantOK: true},
		{name: "windows space", path: `C:\Users\me\My Downloads`, windows: true, want: `"C:\Users\me\My Downloads"`, wantOK: true},
		{name: "windows comma", path: `D:\a,b\dl`, windows: true, want: `"D:\a,b\dl"`, wantOK: true},
		{name: "windows UNC", path: `\\server\share\dl`, windows: true, want: `\\server\share\dl`, wantOK: true},
		{name: "windows plain UNC root", path: `\\server\share\`, windows: true, want: `\\server\share\`, wantOK: true},
		{name: "windows drive root", path: `C:\`, windows: true, want: `C:\`, wantOK: true},
		{name: "windows extended path without trailing backslash", path: `\\?\C:\My Downloads`, windows: true, want: `"\\?\C:\My Downloads"`, wantOK: true},
		{name: "leading hyphen is quoted", path: "-foo.bar", windows: true, want: `"-foo.bar"`, wantOK: true},
		{name: "windows quoted UNC root with trailing backslash keeps placeholder", path: `\\server\My Share\`, windows: true, want: outputDirectoryPlaceholder},
		{name: "windows extended drive root with trailing backslash keeps placeholder", path: `\\?\C:\`, windows: true, want: outputDirectoryPlaceholder},
		{name: "control characters keep placeholder", path: "/tmp/a\nb\x1b[2J", want: outputDirectoryPlaceholder},
		{name: "control character with substitution keeps placeholder", path: "/tmp/a\x01$(touch PWNED)", want: outputDirectoryPlaceholder},
		{name: "control character with double quote keeps placeholder", path: "/tmp/a\x01\"$(x)\"", want: outputDirectoryPlaceholder},
		{name: "windows control characters keep placeholder", path: "C:\\a\x1b", windows: true, want: outputDirectoryPlaceholder},
		{name: "windows dollar keeps placeholder", path: `C:\$Recycle.Bin\dl`, windows: true, want: outputDirectoryPlaceholder},
		{name: "windows subexpression keeps placeholder", path: `C:\a $(calc)`, windows: true, want: outputDirectoryPlaceholder},
		{name: "windows backtick keeps placeholder", path: "C:\\a`b", windows: true, want: outputDirectoryPlaceholder},
		{name: "windows percent keeps placeholder", path: `D:\100%\dl`, windows: true, want: outputDirectoryPlaceholder},
		{name: "windows double quote keeps placeholder", path: `C:\a"b`, windows: true, want: outputDirectoryPlaceholder},
		{name: "windows left smart double quote keeps placeholder", path: "C:\\a\u201c ; calc", windows: true, want: outputDirectoryPlaceholder},
		{name: "windows right smart double quote keeps placeholder", path: "C:\\a\u201d ; calc", windows: true, want: outputDirectoryPlaceholder},
		{name: "windows low smart double quote keeps placeholder", path: "C:\\a\u201e ; calc", windows: true, want: outputDirectoryPlaceholder},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			formatted, ok := formatShellArgument(test.path, test.windows)
			if ok != test.wantOK {
				t.Fatalf("formatShellArgument(%q, %v) ok=%v, want %v (formatted=%q)", test.path, test.windows, ok, test.wantOK, formatted)
			}
			if ok && string(formatted) != test.want {
				t.Fatalf("formatShellArgument(%q, %v) = %s, want %s", test.path, test.windows, formatted, test.want)
			}
			if got := string(recoveryOutputDirectoryArg(test.path, test.windows)); got != test.want {
				t.Fatalf("recoveryOutputDirectoryArg(%q, %v) = %s, want %s", test.path, test.windows, got, test.want)
			}
		})
	}
}

// A POSIX shell must hand the quoted text back as exactly the original path.
func TestFormatShellPathRoundTripsThroughPOSIXShell(t *testing.T) {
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
		quoted, ok := formatShellArgument(path, false)
		if !ok {
			t.Fatalf("formatShellArgument(%q, false) unexpectedly fell back to placeholder", path)
		}
		output, err := exec.CommandContext(context.Background(), shell, "-c", "printf %s "+string(quoted)).Output()
		if err != nil || string(output) != path {
			t.Fatalf("sh received %q (err=%v) for %s, want %q", output, err, quoted, path)
		}
	}
}

// Nothing a printed command contains may run when pasted: the shell must
// receive either the exact path or the inert placeholder, never side effects.
func TestFormatShellPathNeverExecutesWhenPastedOnPOSIX(t *testing.T) {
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
		quoted := string(recoveryOutputDirectoryArg(path, false))
		// Paste it the way a user would: as an argument on a command line.
		command := "printf %s " + quoted
		if quoted == outputDirectoryPlaceholder {
			command = "true " + quoted // a redirection from a missing file: fails, runs nothing
		}
		_ = exec.CommandContext(context.Background(), shell, "-c", command).Run()
		if _, statErr := os.Stat(witness); statErr == nil {
			t.Fatalf("pasting %s for %q executed a command", quoted, path)
		}
		if quoted != outputDirectoryPlaceholder && (strings.Contains(quoted, `"`) || !strings.HasPrefix(quoted, "'")) {
			t.Fatalf("recoveryOutputDirectoryArg(%q) = %s is neither single-quoted nor the placeholder", path, quoted)
		}
	}
}

func TestReceiveRecoveryCommandsNameTheOutputDirectory(t *testing.T) {
	directory := "/home/me/My Downloads"
	wantArg := `'/home/me/My Downloads'`
	if hostShellIsWindows() {
		directory = `C:\Users\me\My Downloads`
		wantArg = `"C:\Users\me\My Downloads"`
	}

	t.Run("paused download offers a runnable resume retry", func(t *testing.T) {
		job := sourceDriftJob(t)
		job.Outcome = transfer.DirectTreeOutcomePaused
		job.TerminationCause, job.TerminationInterruption = context.Canceled, transfer.TransferInterruptionCanceled
		job.Progress.DiscoveredFiles++
		job.Progress.FileOutcomes.PausedFiles++
		_, output, operation := reportSourceDriftAt(t, job, context.Canceled, engine.ReceiveRetentionCheckpoints, directory)
		assertContainsAndExcludes(t, output, []string{
			fmt.Sprintf("Retry with wind resume retry -o %s --operation %x and the same link and selection.", wantArg, operation.Bytes()),
		}, []string{outputDirectoryPlaceholder})
	})

	t.Run("retained cleanup names list and discard targets without trailing period on path", func(t *testing.T) {
		_, output, operation := reportSourceDriftAt(t, sourceDriftJob(t), nil, engine.ReceiveRetentionCheckpoints, directory)
		assertContainsAndExcludes(t, output, []string{
			fmt.Sprintf("Look for operation ID %x in: wind resume list -o %s\n", operation.Bytes(), wantArg),
			fmt.Sprintf("run wind resume discard -o %s --item <N> in an interactive terminal.", wantArg),
		}, []string{outputDirectoryPlaceholder, wantArg + "."})
	})

	t.Run("share stopped cleanup names list and discard targets", func(t *testing.T) {
		operation, jobID := newGetReportingIDs(t)
		app, stderr := newSourceDriftReportingApp(t)
		runtime, err := app.newCommandRuntime(commandGet, observationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		job := sourceDriftJob(t)
		job.SourceDriftFault = transfer.JobResult{}.SourceDriftFault
		settled, err := engine.SettleReceive(engine.ReceiveSettlementInput{
			Result: job, Destination: t.TempDir(), Operation: operation, Job: jobID,
		})
		if err != nil {
			t.Fatal(err)
		}
		settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
		settled.Value.Recovery.ShareStop = engine.ReceiveShareStopSender
		_ = app.reportEngineReceive(settled, receiveReportContext{outputDirectory: directory}, runtime, nil)
		runtime.Close()
		assertContainsAndExcludes(t, stderr.String(), []string{
			fmt.Sprintf("Look for operation ID %x in: wind resume list -o %s\n", operation.Bytes(), wantArg),
			fmt.Sprintf("run wind resume discard -o %s --item <N> in an interactive terminal.", wantArg),
		}, []string{outputDirectoryPlaceholder})
	})
}
