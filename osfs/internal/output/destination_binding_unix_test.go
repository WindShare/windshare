//go:build linux || darwin

package output

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestUnixPlatformDestinationBindingClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		step destinationBindingStep
		err  error
		want DestinationBindingReason
	}{
		{"open ENOTDIR", bindingStepOpenContainer, unix.ENOTDIR, DestinationBindingNotADirectory},
		{"probe ENOTDIR stays unclassified", bindingStepProbeDestination, unix.ENOTDIR, 0},
		{"open EROFS", bindingStepOpenContainer, unix.EROFS, DestinationBindingReadOnly},
		{"probe EROFS", bindingStepProbeDestination, unix.EROFS, DestinationBindingReadOnly},
		{"open ENOSPC", bindingStepOpenContainer, unix.ENOSPC, DestinationBindingNoSpace},
		{"probe EDQUOT", bindingStepProbeDestination, unix.EDQUOT, DestinationBindingNoSpace},
		{"probe ENOENT (procfs)", bindingStepProbeDestination, unix.ENOENT, 0},
		{"open EACCES", bindingStepOpenContainer, unix.EACCES, DestinationBindingAccessDenied},
		{"probe EIO", bindingStepProbeDestination, unix.EIO, DestinationBindingIO},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diag, ok := DiagnosticFor(diagnoseDestinationBindingFailure(tc.step, tc.err))
			if !ok || diag.DestinationBinding != tc.want {
				t.Fatalf("DiagnosticFor = (%+v, %t), want reason %v", diag, ok, tc.want)
			}
		})
	}
}
