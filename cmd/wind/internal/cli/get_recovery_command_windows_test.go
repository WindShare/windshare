package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const windowsArgvHelperEnv = "WINDSHARE_TEST_DUMP_ARGV"

func TestWindowsShellArgvHelper(t *testing.T) {
	if os.Getenv(windowsArgvHelperEnv) != "1" {
		return
	}
	marker := slices.Index(os.Args, "--")
	if marker < 0 {
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Args[marker+1:]); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func TestFormatShellPathRoundTripsThroughWindowsShells(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{
		`C:\Users\me\Downloads`,
		`C:\Users\me\v1.2_final-x+y:z`,
		`C:\`,
		`\\server\share\dl`,
		`\\server\share\`,
		`C:\Users\me\My Downloads`,
		`D:\a,b\dl`,
		`C:\Users\me\a'b`,
		`C:\Users\me\a&b;c(d)#e@f^g`,
		`C:\Users\me\下载 文件`,
		`\\?\C:\My Downloads`,
	}
	env := append(os.Environ(), windowsArgvHelperEnv+"=1")

	t.Run("cmd.exe", func(t *testing.T) {
		comspec, err := exec.LookPath("cmd.exe")
		if err != nil {
			t.Skip("cmd.exe unavailable")
		}
		for _, path := range paths {
			formatted, ok := formatShellArgument(path, true)
			if !ok {
				t.Fatalf("formatShellArgument(%q, true) fell back to placeholder", path)
			}
			cmd := exec.CommandContext(context.Background(), comspec)
			cmd.Env = env
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CmdLine: fmt.Sprintf(`"%s" /d /c ""%s" -test.run=^TestWindowsShellArgvHelper$ -- -o %s --operation abc"`, comspec, exe, formatted),
			}
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("cmd.exe failed for %s: %v\noutput=%q", formatted, err, output)
			}
			got := decodeArgvLine(t, output)
			want := []string{"-o", path, "--operation", "abc"}
			if !slices.Equal(got, want) {
				t.Fatalf("cmd.exe passed %q for %s, want %q", got, formatted, want)
			}
		}
	})

	for _, shellName := range []string{"powershell.exe", "pwsh.exe"} {
		shellPath, err := exec.LookPath(shellName)
		if err != nil {
			continue
		}
		t.Run(shellName, func(t *testing.T) {
			// Batch all cases into one PowerShell invocation to keep test startup fast.
			var script strings.Builder
			script.WriteString("[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)\n")
			for _, path := range paths {
				formatted, ok := formatShellArgument(path, true)
				if !ok {
					t.Fatalf("formatShellArgument(%q, true) fell back to placeholder", path)
				}
				fmt.Fprintf(&script, "& '%s' '-test.run=^TestWindowsShellArgvHelper$' '--' -o %s --operation abc\n", strings.ReplaceAll(exe, "'", "''"), formatted)
			}
			cmd := exec.CommandContext(context.Background(), shellPath, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script.String())
			cmd.Env = env
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\noutput=%q", shellName, err, output)
			}
			lines := decodeArgvLines(t, output)
			if len(lines) != len(paths) {
				t.Fatalf("%s produced %d lines, want %d\noutput=%q", shellName, len(lines), len(paths), output)
			}
			for i, path := range paths {
				want := []string{"-o", path, "--operation", "abc"}
				if !slices.Equal(lines[i], want) {
					t.Fatalf("%s passed %q for %q, want %q", shellName, lines[i], path, want)
				}
			}
		})
	}
}

func TestFormatShellPathNeverExecutesInWindowsShells(t *testing.T) {
	workDir := t.TempDir()
	witness := filepath.Join(workDir, "PWNED")
	const (
		psTouch  = "Set-Content -Path PWNED -Value 1"
		cmdTouch = "echo 1 > PWNED"
	)
	cases := []struct {
		path              string
		expectPlaceholder bool
	}{
		{path: "C:\\a\u201c ; " + psTouch + " ; \u201db", expectPlaceholder: true},
		{path: "C:\\a\u201d ; " + psTouch + " ; \u201cb", expectPlaceholder: true},
		{path: "C:\\a\u201e ; " + psTouch + " ; \u201db", expectPlaceholder: true},
		{path: `C:\a $(` + psTouch + `)`, expectPlaceholder: true},
		{path: "C:\\a`" + psTouch, expectPlaceholder: true},
		{path: "C:\\a\x01$(" + psTouch + ")", expectPlaceholder: true},
		{path: `C:\a" & ` + cmdTouch + ` & "`, expectPlaceholder: true},
		{path: `D:\100%\dl`, expectPlaceholder: true},
		{path: `\\server\My Share\`, expectPlaceholder: true},
		{path: `\\?\C:\`, expectPlaceholder: true},
		// Legal metacharacters stay double-quoted and must remain inert when pasted.
		{path: `C:\a & ` + cmdTouch, expectPlaceholder: false},
		{path: `C:\a ; ` + psTouch, expectPlaceholder: false},
		{path: `C:\a | ` + psTouch, expectPlaceholder: false},
	}

	comspec, _ := exec.LookPath("cmd.exe")
	var psQuotedScript strings.Builder
	for _, tc := range cases {
		arg := string(recoveryOutputDirectoryArg(tc.path, true))
		gotPlaceholder := arg == outputDirectoryPlaceholder
		if gotPlaceholder != tc.expectPlaceholder {
			t.Fatalf("recoveryOutputDirectoryArg(%q, true) = %s (placeholder=%v), want placeholder=%v", tc.path, arg, gotPlaceholder, tc.expectPlaceholder)
		}
		if comspec != "" {
			cmd := exec.CommandContext(context.Background(), comspec)
			cmd.Dir = workDir
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CmdLine: fmt.Sprintf(`"%s" /d /c "echo %s"`, comspec, arg),
			}
			_ = cmd.Run()
		}
		if !gotPlaceholder {
			if !strings.HasPrefix(arg, `"`) || !strings.HasSuffix(arg, `"`) {
				t.Fatalf("expected double-quoted Windows arg for %q, got %s", tc.path, arg)
			}
			fmt.Fprintf(&psQuotedScript, "Write-Output -InputObject %s\n", arg)
		}
	}

	for _, shellName := range []string{"powershell.exe", "pwsh.exe"} {
		shellPath, err := exec.LookPath(shellName)
		if err != nil {
			continue
		}
		// Run quoted payloads in a clean script so parse errors from the placeholder
		// cannot mask execution of quoted lines.
		cmd := exec.CommandContext(context.Background(), shellPath, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psQuotedScript.String())
		cmd.Dir = workDir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s failed on quoted payloads: %v\noutput=%q", shellName, err, output)
		}
		// Confirm the inert placeholder itself fails to parse without side effects.
		placeholderCmd := exec.CommandContext(context.Background(), shellPath, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Write-Output "+outputDirectoryPlaceholder)
		placeholderCmd.Dir = workDir
		_ = placeholderCmd.Run()
	}

	if _, err := os.Stat(witness); err == nil {
		t.Fatalf("pasting formatted Windows path created witness file %s", witness)
	}
}

func decodeArgvLine(t *testing.T, output []byte) []string {
	t.Helper()
	lines := decodeArgvLines(t, output)
	if len(lines) != 1 {
		t.Fatalf("got %d argv lines, want 1\noutput=%q", len(lines), output)
	}
	return lines[0]
}

func decodeArgvLines(t *testing.T, output []byte) [][]string {
	t.Helper()
	var result [][]string
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "[") {
			continue
		}
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatalf("decode argv json %q: %v", line, err)
		}
		result = append(result, args)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}
