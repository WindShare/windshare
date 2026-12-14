//go:build linux || darwin

package output

import (
	"errors"
	"os"
	"testing"

	transferfault "github.com/windshare/windshare/core/transfer/fault"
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
		{"open ENAMETOOLONG", bindingStepOpenContainer, unix.ENAMETOOLONG, DestinationBindingInvalidPath},
		{"probe ENAMETOOLONG stays unclassified", bindingStepProbeDestination, unix.ENAMETOOLONG, 0},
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

func TestUnixNoSpaceEscalatesOutputFaultsToOutputPause(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		fileLocal bool
		code      transferfault.OutputCode
		cause     error
		wantScope transferfault.Scope
		wantCode  transferfault.OutputCode
	}{
		{"file write ENOSPC", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"file write EDQUOT", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: unix.EDQUOT}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"mkdir ENOSPC", false, transferfault.OutputNamespaceUnsafe, &os.PathError{Op: "mkdir", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"name map ENOSPC", true, transferfault.OutputNamespaceUnsafe, &os.PathError{Op: "write", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"operation create ENOSPC", false, transferfault.OutputOwnership, &os.PathError{Op: "open", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"file EIO stays file-local", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: unix.EIO}, transferfault.ScopeFileLocal, transferfault.OutputStateIO},
		{"unsupported filesystem kept", false, transferfault.OutputUnsupportedFilesystem, &os.PathError{Op: "write", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputUnsupportedFilesystem},
		{"contract code kept", false, transferfault.OutputContract, &os.PathError{Op: "write", Err: unix.ENOSPC}, transferfault.ScopeOutputPause, transferfault.OutputContract},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.fileLocal {
				err = wrapFileFaultError(tc.code, "test", tc.cause)
			} else {
				err = wrapOutputFaultError(tc.code, "test", tc.cause)
			}
			boundary, ok := errors.AsType[*transferfault.BoundaryError](err)
			if !ok {
				t.Fatalf("wrapped error %v carries no fault", err)
			}
			gotCode, isOutput := boundary.Fault().OutputCode()
			if !isOutput || boundary.Fault().Scope() != tc.wantScope || gotCode != tc.wantCode {
				t.Fatalf("fault = %v, want scope=%v code=%v", boundary.Fault(), tc.wantScope, tc.wantCode)
			}
		})
	}
}
