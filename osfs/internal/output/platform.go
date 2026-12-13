package output

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const (
	// ControlDirName keeps transfer state outside the public result tree.
	ControlDirName   = ".windshare-tmp"
	taskLockFileName = "task.lock"
	journalFileName  = "state.log"
	authorityIDFile  = "authority.id"

	probePrefix     = ".windshare-tmp.probe-"
	privateDirMode  = fs.FileMode(0o700)
	publicDirMode   = fs.FileMode(0o755)
	privateFileMode = fs.FileMode(0o600)
	publicFileMode  = fs.FileMode(0o644)
)

type RootDisposition uint8

const (
	CallerProvidedContainer RootDisposition = iota + 1
	AuthorityCreatedRoot
)

type EntryKind uint8

const (
	EntryAbsent EntryKind = iota
	EntryRegularFile
	EntryDirectory
	EntryOther
)

var (
	errStageDisplaced            = errors.New("osfs: staged name no longer identifies the downloaded file")
	errPublicationUnverified     = errors.New("osfs: cannot confirm published file identity")
	errResultDirectoryUnverified = errors.New("osfs: cannot verify reserved directory identity")
)

// The open file pins identity for this transaction only. Paths remain relative
// to pinned directories, even when the user moves the destination tree.
type stagedFile struct {
	dir  *Dir
	name string
	file *os.File
}

const publicationIdentityPrefix = "native-v1:"

// publicationIdentity binds a pending publication record to the open staging
// writer's persistent native file object so restart recovery infers a missing
// delivery receipt only for that exact file. Empty means the destination
// filesystem does not provide persistent, rename-stable file identities.
type publicationIdentity string

func formatPublicationIdentity(key string) publicationIdentity {
	sum := sha256.Sum256([]byte(key))
	return publicationIdentity(publicationIdentityPrefix + hex.EncodeToString(sum[:]))
}

func (id publicationIdentity) valid() bool {
	digest, ok := strings.CutPrefix(string(id), publicationIdentityPrefix)
	if !ok || len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// A retry can hold an exclusive-create intent without owning a file. Closing
// invalidates the directory as well, so a failed commit cannot reopen a writer.
func (s *stagedFile) closed() bool { return s.file == nil && s.dir == nil }

// Only a guarded retry enters a transaction without an open writer. Its first
// successful create must replace the journal guard before the writer is lost.
func (s *stagedFile) pendingRetry() bool { return s.dir != nil && s.file == nil }

func (s *stagedFile) ensureWriter() error {
	if s.file != nil {
		return nil
	}
	if s.dir == nil {
		return fs.ErrClosed
	}
	file, err := openChildFile(s.dir, s.name, os.O_RDWR|os.O_CREATE|os.O_EXCL, publicFileMode)
	if err != nil {
		return err
	}
	s.file = file
	return nil
}

func (s *stagedFile) writeAt(data []byte, offset int64) error {
	if s.file != nil {
		_, err := s.file.WriteAt(data, offset)
		return err
	}
	if err := s.ensureWriter(); err != nil {
		return err
	}
	if _, err := s.file.WriteAt(data, offset); err != nil {
		// A failed first write has no accepted ranges. Keep the guarded slot
		// retryable, but never remove an entry that displaced our writer.
		return errors.Join(err, s.abortCreation())
	}
	return nil
}

func (s *stagedFile) abortCreation() error {
	if s.file == nil {
		return s.close()
	}
	return errors.Join(unlinkVerifiedFile(s.dir, s.name, s.file), s.close())
}

// A pending retry owns no directory entry. Removing its guard while occupied
// would allow a later fresh start to unlink the replacement.
func (s *stagedFile) retire() error {
	if s.file != nil {
		return unlinkVerifiedFile(s.dir, s.name, s.file)
	}
	if s.dir == nil {
		return fs.ErrClosed
	}
	kind, _, err := lstatChild(s.dir, s.name)
	if err != nil {
		return err
	}
	if kind != EntryAbsent {
		return errStageDisplaced
	}
	return nil
}

func (s *stagedFile) close() error {
	s.dir = nil
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

func (s *stagedFile) publish(parent *Dir, name string) error {
	if err := validName(s.name); err != nil {
		return err
	}
	if err := validName(name); err != nil {
		return err
	}
	return s.publishNoReplace(parent, name)
}

// DestinationCapabilities reports whether the destination supports atomic
// no-replace publication required for safe resumable downloads.
type DestinationCapabilities struct {
	SafePublish             bool
	SafePublishReason       string
	OperationRecovery       bool
	OperationRecoveryReason string
	valid                   bool
}

func (c DestinationCapabilities) Valid() bool { return c.valid }

func (c DestinationCapabilities) ValidateSupport() error {
	if !c.valid {
		return ErrUnsupportedOutput
	}
	if !c.SafePublish || !c.OperationRecovery {
		return ErrUnsupportedOutput
	}
	return nil
}

// Dir is an open, verified directory handle that pins the directory without
// repeatedly opening and closing os.Root on every child syscall.
type Dir struct {
	path   string
	handle *os.File
	info   os.FileInfo
	// A live handle's number is not necessarily persistent across mounts.
	fileNumber uint64
}

// The reservation already carries a random ID and a digest binding the task,
// name and authority. Only filesystems with volatile numbers need to put that
// evidence inside the result root itself.
type resultRootIdentity struct {
	Method rootIdentityMethod
	Number uint64
}

type rootIdentityMethod string

const (
	rootByNumber      rootIdentityMethod = "file-number"
	rootByMarker      rootIdentityMethod = "reservation-marker"
	rootByReservation rootIdentityMethod = "reservation-only"
)

func nativeRootIdentity(number uint64) resultRootIdentity {
	if number == 0 {
		return resultRootIdentity{Method: rootByReservation}
	}
	return resultRootIdentity{Method: rootByNumber, Number: number}
}

func (id resultRootIdentity) verify(dir *Dir, res receivecontract.DestinationReservation) error {
	switch id.Method {
	case rootByNumber:
		current, err := resultIdentityFor(dir)
		if err != nil || current.Method != rootByNumber {
			return errors.Join(errResultDirectoryUnverified, err)
		}
		if current.Number != id.Number {
			return ErrUnsafeNamespace
		}
	case rootByMarker:
		f, err := openResultMarker(dir, res)
		if err != nil {
			return err
		}
		return f.Close()
	case rootByReservation:
		// The no-follow directory open is the strongest evidence available.
	default:
		return errResultDirectoryUnverified
	}
	return nil
}

func resultMarkerName(res receivecontract.DestinationReservation) string {
	return ControlDirName + "." + hex.EncodeToString(res.ID().Bytes()) + ".root"
}

func publishResultMarker(opDir, resultDir *Dir, res receivecontract.DestinationReservation) error {
	// Stage privately so a short write or a crash cannot leave a partial
	// credential in the user's tree. Publication never replaces another entry.
	name := resultMarkerName(res)
	f, err := openChildFile(opDir, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, privateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(res.Digest().Bytes()); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	stage := stagedFile{dir: opDir, name: name, file: f}
	return stage.publish(resultDir, name)
}

func openReadOnlyChild(dir *Dir, name string) (*os.File, error) {
	return openChildFile(dir, name, os.O_RDONLY, 0)
}

func openResultMarker(dir *Dir, res receivecontract.DestinationReservation) (*os.File, error) {
	f, err := openReadOnlyChild(dir, resultMarkerName(res))
	if err != nil {
		return nil, err
	}
	digest := res.Digest()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(digest)+1)))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !bytes.Equal(data, digest[:]) {
		return nil, errors.Join(ErrUnsafeNamespace, f.Close())
	}
	return f, nil
}

// A marker may have been moved or replaced by the user. Only the exact
// reservation can authorize cleanup outside the operation's private directory.
func removeResultMarker(
	dir *Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*Dir, time.Time) error,
) (mtimeDenied bool, err error) {
	f, err := openResultMarker(dir, res)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The root may already have its final source timestamp.
	info, err := dir.handle.Stat()
	if err != nil {
		return false, errors.Join(err, f.Close())
	}
	unlinkErr := unlinkVerifiedFile(dir, resultMarkerName(res), f)
	closeErr := f.Close()
	if unlinkErr != nil {
		if errors.Is(unlinkErr, errStageDisplaced) || errors.Is(unlinkErr, fs.ErrNotExist) {
			return false, closeErr
		}
		return false, errors.Join(unlinkErr, closeErr)
	}

	// FAT can allow unlink but deny explicit timestamps. Once the marker is
	// gone, retrying cleanup cannot recover the previous directory time.
	restoreErr := restoreTime(dir, info.ModTime())
	if errors.Is(restoreErr, fs.ErrPermission) {
		return true, closeErr
	}
	return false, errors.Join(restoreErr, closeErr)
}

func openedDir(handle *os.File) (*Dir, error) {
	info, err := handle.Stat()
	if err != nil {
		// An unavailable attribute query says nothing about a replacement.
		return nil, errors.Join(err, handle.Close())
	}
	if !info.IsDir() {
		return nil, errors.Join(ErrUnsafeNamespace, handle.Close())
	}
	return &Dir{path: handle.Name(), handle: handle, info: info}, nil
}

func (d *Dir) Path() string {
	if d == nil {
		return ""
	}
	return d.path
}

func (d *Dir) Close() error {
	if d == nil || d.handle == nil {
		return nil
	}
	err := d.handle.Close()
	d.handle = nil
	return err
}

func (d *Dir) SameDirectory(other *Dir) bool {
	if d == nil || other == nil || d.info == nil || other.info == nil {
		return false
	}
	return os.SameFile(d.info, other.info)
}

func (d *Dir) Sync() error {
	if d == nil || d.handle == nil {
		return fs.ErrClosed
	}
	return syncDir(d.handle)
}

// OpenContainer opens an existing destination directory (following a final
// symlink/junction once through the kernel) or creates it when create is true.
func OpenContainer(path string, create bool) (*Dir, RootDisposition, error) {
	if path == "" {
		return nil, 0, ErrUnsafeNamespace
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := os.Lstat(abs)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(abs, publicDirMode); err != nil {
			return nil, 0, annotateMkdirAllError(err)
		}
		dir, err := openDirHandle(abs)
		if err != nil {
			return nil, 0, err
		}
		return dir, AuthorityCreatedRoot, nil
	}
	if err != nil {
		if !create && errors.Is(err, fs.ErrNotExist) {
			return nil, 0, annotateNotExistAncestor(abs, err)
		}
		return nil, 0, err
	}
	resolved, expected, err := resolveContainerTarget(abs, info, os.Stat)
	if err != nil {
		return nil, 0, err
	}
	dir, err := openVerifiedDirHandle(resolved, expected)
	if err != nil {
		return nil, 0, err
	}
	return dir, CallerProvidedContainer, nil
}

// annotateMkdirAllError distinguishes an existing non-directory ancestor from a
// missing drive or path on Windows, where Go's os.MkdirAll uses syscall.ENOTDIR
// (an alias for ERROR_PATH_NOT_FOUND).
func annotateMkdirAllError(err error) error {
	pathErr, ok := errors.AsType[*os.PathError](err)
	if !ok || pathErr == nil || pathErr.Path == "" {
		return err
	}
	if stat, statErr := os.Stat(pathErr.Path); statErr == nil && !stat.IsDir() {
		return errors.Join(ErrNotDirectory, err)
	}
	return err
}

// annotateNotExistAncestor mirrors annotateMkdirAllError for create=false opens
// on Windows, where os.Lstat returns ERROR_PATH_NOT_FOUND (matching
// fs.ErrNotExist) rather than POSIX ENOTDIR for paths under a regular file.
func annotateNotExistAncestor(abs string, err error) error {
	for cur := filepath.Dir(abs); ; {
		if stat, statErr := os.Stat(cur); statErr == nil {
			if !stat.IsDir() {
				return errors.Join(ErrNotDirectory, err)
			}
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return err
		}
		cur = parent
	}
}

func ValidComponent(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return ErrUnsafeNamespace
	}
	return nil
}

func validName(name string) error {
	if err := ValidComponent(name); err != nil {
		return err
	}
	return validateNativeName(name)
}

// ProbeDestination verifies that the destination filesystem supports atomic
// no-replace file publication using a temporary scratch directory that is
// removed before returning.
func ProbeDestination(root *Dir) (caps DestinationCapabilities, resultErr error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return DestinationCapabilities{}, err
	}
	probeName := probePrefix + hex.EncodeToString(nonce[:])
	if err := mkdirChild(root, probeName, privateDirMode); err != nil {
		return DestinationCapabilities{}, fmt.Errorf("create destination probe: %w", err)
	}
	probeDir, err := openChildDir(root, probeName)
	if err != nil {
		_ = removeChild(root, probeName, true)
		return DestinationCapabilities{}, err
	}
	defer func() {
		_ = removeChild(probeDir, "src", false)
		_ = removeChild(probeDir, "existing", false)
		_ = removeChild(probeDir, "published", false)
		closeErr := probeDir.Close()
		removeErr := removeChild(root, probeName, true)
		resultErr = errors.Join(resultErr, closeErr, removeErr)
		if resultErr != nil {
			caps = DestinationCapabilities{}
		}
	}()

	src, err := openChildFile(probeDir, "src", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return DestinationCapabilities{}, err
	}
	stage := stagedFile{dir: probeDir, name: "src", file: src}
	defer func() { resultErr = errors.Join(resultErr, stage.close()) }()
	existing, err := openChildFile(probeDir, "existing", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return DestinationCapabilities{}, err
	}
	if err := existing.Close(); err != nil {
		return DestinationCapabilities{}, err
	}

	// Verify no-replace fails with collision when target exists.
	collisionErr := stage.publish(probeDir, "existing")
	if errors.Is(collisionErr, ErrUnsupportedOutput) {
		return DestinationCapabilities{
			SafePublish:             false,
			SafePublishReason:       "unsafe-publication",
			OperationRecovery:       false,
			OperationRecoveryReason: "unsafe-publication",
			valid:                   true,
		}, nil
	}
	if !errors.Is(collisionErr, ErrNamespaceCollision) && !errors.Is(collisionErr, fs.ErrExist) {
		if collisionErr == nil {
			return DestinationCapabilities{
				SafePublish:             false,
				SafePublishReason:       "unsafe-publication",
				OperationRecovery:       false,
				OperationRecoveryReason: "unsafe-publication",
				valid:                   true,
			}, nil
		}
		return DestinationCapabilities{}, collisionErr
	}

	// Verify no-replace succeeds when target is absent.
	publishErr := stage.publish(probeDir, "published")
	if errors.Is(publishErr, ErrUnsupportedOutput) {
		return DestinationCapabilities{
			SafePublish:             false,
			SafePublishReason:       "unsafe-publication",
			OperationRecovery:       false,
			OperationRecoveryReason: "unsafe-publication",
			valid:                   true,
		}, nil
	}
	if publishErr != nil {
		return DestinationCapabilities{}, publishErr
	}

	return DestinationCapabilities{
		SafePublish:             true,
		SafePublishReason:       "none",
		OperationRecovery:       true,
		OperationRecoveryReason: "none",
		valid:                   true,
	}, nil
}

// DirLock holds an exclusive destination-scoped OS coordination lock anchored
// to the destination container itself rather than a file inside .windshare-tmp,
// allowing .windshare-tmp to be created and removed while locked. Callers must
// release a DirLock on the same goroutine that acquired it.
type DirLock struct {
	release func() error
}

func (l *DirLock) Close() error {
	if l == nil || l.release == nil {
		return nil
	}
	release := l.release
	l.release = nil
	return release()
}

// FileLock holds a non-blocking exclusive OS-level task file lock
// (flock / LockFileEx).
type FileLock struct {
	file    *os.File
	release func() error
}

func (l *FileLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	var err error
	if l.release != nil {
		err = l.release()
	}
	err = errors.Join(err, l.file.Close())
	l.file = nil
	l.release = nil
	return err
}

// acquireLockFile acquires a non-blocking exclusive task lock. Keeping all
// task lock acquisitions non-blocking guarantees deadlock-free ordering with
// blocking DirLock acquisitions.
func acquireLockFile(dir *Dir, name string, existingOnly bool) (*FileLock, bool, error) {
	created := false
	f, err := openChildFile(dir, name, os.O_RDWR, privateFileMode)
	if errors.Is(err, fs.ErrNotExist) && !existingOnly {
		f, err = openChildFile(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
		created = err == nil
		if errors.Is(err, fs.ErrExist) {
			f, err = openChildFile(dir, name, os.O_RDWR, privateFileMode)
		}
	}
	if err != nil {
		return nil, false, err
	}
	release, err := lockFile(f)
	if err != nil {
		return nil, created, errors.Join(err, f.Close())
	}
	return &FileLock{file: f, release: release}, created, nil
}

func setFileModifiedTimeCatalog(f *os.File, modified catalog.ModifiedTime) error {
	if !modified.Present() {
		return nil
	}
	return setFileModifiedTime(f, time.Unix(modified.Seconds(), int64(modified.Nanoseconds())))
}

func setDirModifiedTimeCatalog(d *Dir, modified catalog.ModifiedTime) error {
	if !modified.Present() {
		return nil
	}
	return setDirModifiedTime(d, time.Unix(modified.Seconds(), int64(modified.Nanoseconds())))
}

func fileMetadataMatches(f *os.File, size uint64, modified catalog.ModifiedTime) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || uint64(info.Size()) != size {
		return false, nil
	}
	return !modified.Present() || info.ModTime().Equal(time.Unix(modified.Seconds(), int64(modified.Nanoseconds()))), nil
}
