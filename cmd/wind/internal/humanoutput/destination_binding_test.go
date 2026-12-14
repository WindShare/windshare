package humanoutput

import (
	"strings"
	"testing"

	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/engine"
)

func TestDestinationBindingFailuresRenderSingleAuthoritativeErrorPerCommand(t *testing.T) {
	t.Parallel()
	const dir = `/downloads/out`
	cases := []struct {
		name       string
		reason     engine.DestinationBindingReason
		wantGet    string
		wantResume string
	}{
		{
			name:       "access denied",
			reason:     engine.DestinationBindingAccessDenied,
			wantGet:    `Output directory "/downloads/out" could not be created, opened, or written: permission denied. Make it writable, or choose another directory with -o.`,
			wantResume: `Output directory "/downloads/out" could not be opened or written: permission denied. Make it writable, or check -o.`,
		},
		{
			name:       "not found",
			reason:     engine.DestinationBindingNotFound,
			wantGet:    `Output directory "/downloads/out" could not be created or opened: path not found. Check -o.`,
			wantResume: `Output directory "/downloads/out" was not found. Check -o.`,
		},
		{
			name:       "not a directory",
			reason:     engine.DestinationBindingNotADirectory,
			wantGet:    `Output directory "/downloads/out" is not a directory. Choose a directory with -o.`,
			wantResume: `Output directory "/downloads/out" is not a directory. Check -o.`,
		},
		{
			name:       "read only",
			reason:     engine.DestinationBindingReadOnly,
			wantGet:    `Output directory "/downloads/out" is on a read-only filesystem. Choose a writable directory with -o.`,
			wantResume: `Output directory "/downloads/out" is on a read-only filesystem. Remount it writable, or check -o.`,
		},
		{
			name:       "unsupported filesystem",
			reason:     engine.DestinationBindingUnsupportedFilesystem,
			wantGet:    `Output directory "/downloads/out" is on a filesystem that does not support safe downloads (common on network shares). Choose a directory on a local disk with -o.`,
			wantResume: `Output directory "/downloads/out" is on a filesystem that does not support safe downloads (common on network shares). Check -o.`,
		},
		{
			name:       "no space",
			reason:     engine.DestinationBindingNoSpace,
			wantGet:    `Output directory "/downloads/out" has no space left on the device. Free disk space, or choose another directory with -o.`,
			wantResume: `Output directory "/downloads/out" has no space left on the device. Free disk space and retry.`,
		},
		{
			name:       "in use",
			reason:     engine.DestinationBindingInUse,
			wantGet:    `Output directory "/downloads/out" is in use by another program. Close the program using it and retry, or choose another directory with -o.`,
			wantResume: `Output directory "/downloads/out" is in use by another program. Close the program using it and retry.`,
		},
		{
			name:       "io",
			reason:     engine.DestinationBindingIO,
			wantGet:    `Output directory "/downloads/out" could not be read or written (I/O error). Check the disk, or choose another directory with -o.`,
			wantResume: `Output directory "/downloads/out" could not be read or written (I/O error). Check the disk and retry.`,
		},
		{
			name:       "changed",
			reason:     engine.DestinationBindingChanged,
			wantGet:    `Output directory "/downloads/out" changed before it could be used. Verify the path and retry, or choose another directory with -o.`,
			wantResume: `Output directory "/downloads/out" changed before it could be used. Verify the path and retry, or check -o.`,
		},
		{
			name:       "invalid path",
			reason:     engine.DestinationBindingInvalidPath,
			wantGet:    `Output directory "/downloads/out" is not a valid directory path. Choose a valid directory path with -o.`,
			wantResume: `Output directory "/downloads/out" is not a valid directory path. Check -o.`,
		},
		{
			name:       "unclassified",
			reason:     0,
			wantGet:    `Output directory "/downloads/out" could not be used. Check that -o names a writable directory or a path where one can be created.`,
			wantResume: `Output directory "/downloads/out" could not be used. Check that -o names an existing writable directory.`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure := engine.Failure{
				Code:               engine.FailureDestinationBinding,
				DestinationPath:    dir,
				DestinationBinding: tc.reason,
			}
			for _, pair := range []struct {
				command CommandKind
				want    string
			}{
				{CommandGet, tc.wantGet},
				{CommandResumeRetry, tc.wantResume},
			} {
				harness := newRenderHarness(t, terminalcanvas.Capabilities{Columns: 500}, false)
				harness.renderer.RenderCommandFailed(pair.command, failure)
				got := harness.buffer.String()
				if !strings.Contains(got, "Error: "+pair.want) {
					t.Fatalf("command=%v output=%q, want %q", pair.command, got, "Error: "+pair.want)
				}
				if strings.Contains(got, "could not be updated safely") {
					t.Fatalf("command=%v leaked generic update wording: %q", pair.command, got)
				}
				if pair.command == CommandResumeRetry && strings.Contains(got, "created") {
					t.Fatalf("resume retry output mentioned directory creation: %q", got)
				}
			}
		})
	}

	t.Run("escapes control characters without doubling windows separators", func(t *testing.T) {
		raw := `C:\Users\me\dl` + "\n\x1b[2J"
		got := commandFailureMessage(CommandGet, engine.Failure{
			Code:               engine.FailureDestinationBinding,
			DestinationPath:    raw,
			DestinationBinding: engine.DestinationBindingAccessDenied,
		})
		wantPrefix := `Output directory "C:\Users\me\dl\n\x1b[2J" could not be created, opened, or written`
		if !strings.HasPrefix(got, wantPrefix) || strings.Contains(got, "\x1b") {
			t.Fatalf("got=%q, want inert prefix %q", got, wantPrefix)
		}
	})

	t.Run("empty path omits empty quotes", func(t *testing.T) {
		got := commandFailureMessage(CommandGet, engine.Failure{
			Code:               engine.FailureDestinationBinding,
			DestinationBinding: engine.DestinationBindingNotADirectory,
		})
		if want := "The output directory is not a directory. Choose a directory with -o."; got != want {
			t.Fatalf("got=%q, want %q", got, want)
		}
	})
}
