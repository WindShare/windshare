//go:build windows

package output

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPlatformDestinationBindingClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		step destinationBindingStep
		err  error
		want DestinationBindingReason
	}{
		{"open ERROR_DIRECTORY", bindingStepOpenContainer, windows.ERROR_DIRECTORY, DestinationBindingNotADirectory},
		{"probe ERROR_DIRECTORY stays unclassified", bindingStepProbeDestination, windows.ERROR_DIRECTORY, 0},
		{"open ERROR_WRITE_PROTECT", bindingStepOpenContainer, windows.ERROR_WRITE_PROTECT, DestinationBindingReadOnly},
		{"probe ERROR_WRITE_PROTECT", bindingStepProbeDestination, windows.ERROR_WRITE_PROTECT, DestinationBindingReadOnly},
		{"open ERROR_DISK_FULL", bindingStepOpenContainer, windows.ERROR_DISK_FULL, DestinationBindingNoSpace},
		{"probe ERROR_HANDLE_DISK_FULL", bindingStepProbeDestination, windows.ERROR_HANDLE_DISK_FULL, DestinationBindingNoSpace},
		{"probe ERROR_SHARING_VIOLATION", bindingStepProbeDestination, windows.ERROR_SHARING_VIOLATION, DestinationBindingInUse},
		{"probe ERROR_PATH_NOT_FOUND stays unclassified", bindingStepProbeDestination, windows.ERROR_PATH_NOT_FOUND, 0},
		{"open ERROR_PATH_NOT_FOUND", bindingStepOpenContainer, windows.ERROR_PATH_NOT_FOUND, DestinationBindingNotFound},
		{"open ERROR_ACCESS_DENIED", bindingStepOpenContainer, windows.ERROR_ACCESS_DENIED, DestinationBindingAccessDenied},
		{"probe ERROR_IO_DEVICE", bindingStepProbeDestination, windows.ERROR_IO_DEVICE, DestinationBindingIO},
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
