//go:build !windows && !linux && !darwin

package containerfs

import (
	"io/fs"
	"os"
	"time"
)

func resolveContainerTarget(string, os.FileInfo, func(string) (os.FileInfo, error)) (string, os.FileInfo, error) {
	return "", nil, ErrUnsupportedOutput
}

type ancestorIdentity struct{}

func preflightAncestorTarget(string, os.FileInfo) (string, ancestorIdentity, error) {
	return "", ancestorIdentity{}, ErrUnsupportedOutput
}
func verifyDeferredAncestorIdentity(string, os.FileInfo, ancestorIdentity) error {
	return ErrUnsupportedOutput
}
func validateMissingContainerSegment(string, bool) error      { return ErrUnsupportedOutput }
func isDeferredLink(string, os.FileInfo) (bool, error)        { return false, ErrUnsupportedOutput }
func classifyDeferredLeafOpenError(_ string, err error) error { return err }

func NativePublicationIdentity(*os.File) (NativeObjectID, error) { return "", ErrUnsupportedOutput }
func DirPersistentIdentity(*Dir) (DirIdentity, error)            { return DirIdentity{}, ErrUnsupportedOutput }
func (*StagedFile) VerifyEntry() error                           { return ErrUnsupportedOutput }
func UnlinkVerifiedFile(*Dir, string, *os.File) error            { return ErrUnsupportedOutput }

func openDirHandle(string) (*Dir, error)                      { return nil, ErrUnsupportedOutput }
func openVerifiedDirHandle(string, os.FileInfo) (*Dir, error) { return nil, ErrUnsupportedOutput }

func OpenChildDir(*Dir, string) (*Dir, error) { return nil, ErrUnsupportedOutput }
func OpenChildFile(*Dir, string, int, fs.FileMode) (*os.File, error) {
	return nil, ErrUnsupportedOutput
}
func OpenChildFileRetry(*Dir, string, int, fs.FileMode, OpenRetryProfile) (*os.File, error) {
	return nil, ErrUnsupportedOutput
}
func LstatChild(*Dir, string) (EntryKind, uint64, error)                 { return 0, 0, ErrUnsupportedOutput }
func MkdirChild(*Dir, string, fs.FileMode) error                         { return ErrUnsupportedOutput }
func removeEmptyDir(string) error                                        { return ErrUnsupportedOutput }
func RemoveEmptyChildDir(*Dir, string) error                             { return ErrUnsupportedOutput }
func RemoveChild(*Dir, string, bool) error                               { return ErrUnsupportedOutput }
func ReadDirNames(*Dir) ([]string, error)                                { return nil, ErrUnsupportedOutput }
func validateNativeName(string) error                                    { return ErrUnsupportedOutput }
func EntryMatchesSpelling(*Dir, string) (bool, error)                    { return false, ErrUnsupportedOutput }
func syncDir(*os.File) error                                             { return ErrUnsupportedOutput }
func SetFileModifiedTime(*os.File, time.Time) error                      { return ErrUnsupportedOutput }
func SetDirModifiedTime(*Dir, time.Time) error                           { return ErrUnsupportedOutput }
func AcquireDirLock(*Dir) (*DirLock, error)                              { return nil, ErrUnsupportedOutput }
func lockFile(*os.File) (func() error, error)                            { return nil, ErrUnsupportedOutput }
func (*StagedFile) Replace(string, fs.FileInfo) error                    { return ErrUnsupportedOutput }
func (*StagedFile) publishNoReplace(*Dir, string, PublicationGate) error { return ErrUnsupportedOutput }
func classifyPlatformError(error) (NativeErrorClass, bool)               { return 0, false }
func isPlatformNotDirectoryError(error) bool                             { return false }
func isPlatformReadOnlyFilesystemError(error) bool                       { return false }
func isPlatformInvalidPathError(error) bool                              { return false }
