package containerfs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

const nativeObjectIDPrefix = "native-v1:"

// NativeObjectID fingerprints every component of the platform's persistent
// file or directory identity. Higher layers decide when that evidence is
// sufficient to authorize recovery.
type NativeObjectID string

func FormatNativeObjectID(key string) NativeObjectID {
	sum := sha256.Sum256([]byte(key))
	return NativeObjectID(nativeObjectIDPrefix + hex.EncodeToString(sum[:]))
}

func (id NativeObjectID) Valid() bool {
	digest, ok := strings.CutPrefix(string(id), nativeObjectIDPrefix)
	if !ok || len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// DirIdentityKind classifies how strongly the underlying filesystem identifies
// a directory across restarts and remounts.
type DirIdentityKind uint8

const (
	// DirIdentityNativeID reports a persistent platform-supplied directory ID.
	DirIdentityNativeID DirIdentityKind = iota + 1
	// DirIdentityVolatile reports a filesystem whose directory numbers change
	// across mounts (e.g. Linux FAT/exFAT or Windows ReFS without FileIdInfo),
	// signaling callers to place a reservation marker inside the directory.
	DirIdentityVolatile
	// DirIdentityNone reports that no directory number is available and callers
	// can rely only on no-follow directory opens.
	DirIdentityNone
)

// DirIdentity describes the strongest persistent identity available for a
// verified directory handle.
type DirIdentity struct {
	Kind     DirIdentityKind
	NativeID NativeObjectID
}

func NumberedDirIdentity(number uint64) DirIdentity {
	if number == 0 {
		return DirIdentity{Kind: DirIdentityNone}
	}
	return DirIdentity{
		Kind:     DirIdentityNativeID,
		NativeID: FormatNativeObjectID(fmt.Sprintf("file-number:%x", number)),
	}
}

// Reopened stages have no exclusive-create history in this writer.
const unknownCreationSize int64 = -1

// StagedFile binds a directory entry name to its open file handle so writes,
// verified unlinks, and atomic no-replace publications never follow a displaced
// entry to an unrelated file.
type StagedFile struct {
	dir          *Dir
	name         string
	file         *os.File
	creationSize int64
}

func NewStagedFile(dir *Dir, name string, file *os.File) StagedFile {
	return StagedFile{dir: dir, name: name, file: file, creationSize: unknownCreationSize}
}

func (s *StagedFile) Dir() *Dir      { return s.dir }
func (s *StagedFile) Name() string   { return s.name }
func (s *StagedFile) File() *os.File { return s.file }

// Closed reports whether both handle and parent directory binding were cleared.
// Closing invalidates the directory as well so a failed commit cannot reopen a
// writer.
func (s *StagedFile) Closed() bool { return s.file == nil && s.dir == nil }

// PendingRetry reports a guarded retry slot holding an exclusive-create intent
// without an open writer. Its first successful create must replace the journal
// guard before the writer is lost.
func (s *StagedFile) PendingRetry() bool { return s.dir != nil && s.file == nil }

func (s *StagedFile) EnsureWriter(mode fs.FileMode) error {
	if s.file != nil {
		return nil
	}
	if s.dir == nil {
		return fs.ErrClosed
	}
	file, err := OpenChildFile(s.dir, s.name, os.O_RDWR|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	s.file = file
	s.creationSize = 0
	return nil
}

func (s *StagedFile) WriteAt(data []byte, offset int64, mode fs.FileMode) error {
	firstRetryWrite := s.file == nil
	if firstRetryWrite {
		if err := s.EnsureWriter(mode); err != nil {
			return err
		}
	}
	n, err := s.file.WriteAt(data, offset)
	// A short write on a full volume can extend the file without adding any
	// accepted ranges. Only bytes reported by this writer explain that growth.
	if n > 0 && s.creationSize != unknownCreationSize {
		s.creationSize = max(s.creationSize, offset+int64(n))
	}
	if err != nil && firstRetryWrite {
		return errors.Join(err, s.AbortCreation())
	}
	return err
}

func (s *StagedFile) VerifySize(expected uint64) error {
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || uint64(info.Size()) != expected {
		return ErrStageSizeMismatch
	}
	return nil
}

// RemoveCreation leaves Close to the caller so best-effort cleanup can never
// mask a writer close failure. A matching handle alone cannot exclude a resize.
func (s *StagedFile) RemoveCreation() error {
	if s.file == nil {
		return nil
	}
	if s.creationSize == unknownCreationSize {
		return fs.ErrInvalid
	}
	if err := s.VerifySize(uint64(s.creationSize)); err != nil {
		return err
	}
	return s.Retire()
}

func (s *StagedFile) AbortCreation() error {
	return errors.Join(s.RemoveCreation(), s.Close())
}

// Retire removes the staged file only when it still identifies this writer.
// A pending retry owns no directory entry; removing its guard while occupied
// would allow a later fresh start to unlink the replacement.
func (s *StagedFile) Retire() error {
	if s.file != nil {
		return UnlinkVerifiedFile(s.dir, s.name, s.file)
	}
	if s.dir == nil {
		return fs.ErrClosed
	}
	kind, _, err := LstatChild(s.dir, s.name)
	if err != nil {
		return err
	}
	if kind != EntryAbsent {
		return ErrStageDisplaced
	}
	return nil
}

func (s *StagedFile) Close() error {
	s.dir = nil
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

func (s *StagedFile) Publish(parent *Dir, name string) error {
	if err := validName(s.name); err != nil {
		return err
	}
	if err := validName(name); err != nil {
		return err
	}
	return s.publishNoReplace(parent, name)
}
