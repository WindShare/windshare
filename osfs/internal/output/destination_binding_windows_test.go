//go:build windows

package output

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	transferfault "github.com/windshare/windshare/core/transfer/fault"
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
		{"probe ERROR_DISK_QUOTA_EXCEEDED", bindingStepProbeDestination, windows.ERROR_DISK_QUOTA_EXCEEDED, DestinationBindingNoSpace},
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

type stubWindowsReparseInfo struct {
	name string
	dir  bool
}

func (i stubWindowsReparseInfo) Name() string { return i.name }
func (i stubWindowsReparseInfo) Size() int64  { return 0 }
func (i stubWindowsReparseInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o600
}
func (i stubWindowsReparseInfo) ModTime() time.Time { return time.Time{} }
func (i stubWindowsReparseInfo) IsDir() bool        { return i.dir }
func (i stubWindowsReparseInfo) Sys() any {
	attrs := uint32(windows.FILE_ATTRIBUTE_REPARSE_POINT)
	if i.dir {
		attrs |= windows.FILE_ATTRIBUTE_DIRECTORY
	}
	return &syscall.Win32FileAttributeData{FileAttributes: attrs}
}

func TestWindowsResolveContainerTargetSeparatesNonLinkReparseFileAndDir(t *testing.T) {
	probeFile := filepath.Join(t.TempDir(), "entry")
	if err := os.WriteFile(probeFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, fileErr := resolveContainerTarget(probeFile, stubWindowsReparseInfo{name: "entry", dir: false}, os.Stat)
	if !errors.Is(fileErr, ErrUnsafeNamespace) || !errors.Is(fileErr, ErrNotDirectory) {
		t.Fatalf("non-link reparse file err = %v, want ErrUnsafeNamespace + ErrNotDirectory", fileErr)
	}
	_, _, dirErr := resolveContainerTarget(probeFile, stubWindowsReparseInfo{name: "entry", dir: true}, os.Stat)
	if !errors.Is(dirErr, ErrUnsafeNamespace) || errors.Is(dirErr, ErrNotDirectory) {
		t.Fatalf("non-link reparse dir err = %v, want ErrUnsafeNamespace without ErrNotDirectory", dirErr)
	}
}

func TestWindowsNoSpaceEscalatesOutputFaultsToOutputPause(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		fileLocal bool
		code      transferfault.OutputCode
		cause     error
		wantScope transferfault.Scope
		wantCode  transferfault.OutputCode
	}{
		{"file write ERROR_DISK_FULL", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"file write ERROR_HANDLE_DISK_FULL", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: windows.ERROR_HANDLE_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"file write ERROR_DISK_QUOTA_EXCEEDED", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: windows.ERROR_DISK_QUOTA_EXCEEDED}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"nt create STATUS_DISK_QUOTA_EXCEEDED", true, transferfault.OutputStateIO, &os.PathError{Op: "openat", Err: ntStatusToError(windows.STATUS_DISK_QUOTA_EXCEEDED, windowsSyncFileOpts)}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"mkdir ERROR_DISK_FULL", false, transferfault.OutputNamespaceUnsafe, &os.PathError{Op: "mkdir", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"name map ERROR_DISK_FULL", true, transferfault.OutputNamespaceUnsafe, &os.PathError{Op: "write", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"operation create ERROR_DISK_FULL", false, transferfault.OutputOwnership, &os.PathError{Op: "open", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputNoSpace},
		{"file IO device error stays file-local", true, transferfault.OutputStateIO, &os.PathError{Op: "write", Err: windows.ERROR_IO_DEVICE}, transferfault.ScopeFileLocal, transferfault.OutputStateIO},
		{"unsupported filesystem kept", false, transferfault.OutputUnsupportedFilesystem, &os.PathError{Op: "write", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputUnsupportedFilesystem},
		{"contract code kept", false, transferfault.OutputContract, &os.PathError{Op: "write", Err: windows.ERROR_DISK_FULL}, transferfault.ScopeOutputPause, transferfault.OutputContract},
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
