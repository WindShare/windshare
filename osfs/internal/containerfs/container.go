package containerfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	probePrefix     = ".windshare-tmp.probe-"
	privateDirMode  = fs.FileMode(0o700)
	publicDirMode   = fs.FileMode(0o755)
	privateFileMode = fs.FileMode(0o600)
)

type EntryKind uint8

const (
	EntryAbsent EntryKind = iota
	EntryRegularFile
	EntryDirectory
	EntryOther
)

// OpenRetryProfile selects bounded retry behavior for OS-specific transient
// open conflicts (such as Windows AV/indexer sharing violations or
// delete-pending races after rename). Non-Windows platforms open directly.
type OpenRetryProfile uint8

const (
	OpenRetryNone OpenRetryProfile = iota
	// OpenRetryShort bounds lock-free header reads that run under DirLock so
	// permanent ACL denials fail immediately while brief races settle.
	OpenRetryShort
	// OpenRetryStandard matches the 10-200ms Windows AV/indexer scan window on
	// files reopened immediately after close and atomic rename.
	OpenRetryStandard
)

// Capabilities reports whether the destination container supports atomic
// no-replace file publication required for safe downloads.
type Capabilities struct {
	SafePublish       bool
	SafePublishReason string
	valid             bool
}

func NewCapabilities(safePublish bool, safePublishReason string) Capabilities {
	return Capabilities{
		SafePublish:       safePublish,
		SafePublishReason: safePublishReason,
		valid:             true,
	}
}

func (c Capabilities) Valid() bool { return c.valid }

func (c Capabilities) ValidateSupport() error {
	if !c.valid || !c.SafePublish {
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

func (d *Dir) FileNumber() uint64 {
	if d == nil {
		return 0
	}
	return d.fileNumber
}

func (d *Dir) ModTime() (time.Time, error) {
	if d == nil || d.handle == nil {
		return time.Time{}, fs.ErrClosed
	}
	info, err := d.handle.Stat()
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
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

// DeferredTarget captures a missing creatable destination validated read-only
// at preflight time so callers can probe or materialize only the missing
// segments under ancestorPath. Deferred walking stays path-based rather than
// handle-stepped to keep POSIX drop-box parents, Windows non-link directory
// reparse ancestors/intermediates (e.g. cloud placeholders), and Win32 path
// normalization working; it rejects symlinks/junctions observed on the ancestor
// or any deferred segment and opens the leaf no-follow (rejecting all reparse
// points on the container root itself), leaving active same-account local races
// outside the threat model.
type DeferredTarget struct {
	ancestorPath string
	ancestorID   ancestorIdentity
	segments     []string
	targetPath   string
}

func (t *DeferredTarget) TargetPath() string {
	if t == nil {
		return ""
	}
	return t.targetPath
}

// OpenExistingContainer opens an existing destination directory, resolving a
// final symlink or junction once through the kernel and pinning the verified
// directory handle.
func OpenExistingContainer(path string) (*Dir, error) {
	root, _, err := PrepareContainer(path, false)
	return root, err
}

func openExistingContainer(abs string, info os.FileInfo) (*Dir, error) {
	resolved, expected, err := resolveContainerTarget(abs, info, os.Stat)
	if err != nil {
		return nil, err
	}
	return openVerifiedDirHandle(resolved, expected)
}

// PrepareContainer opens an existing destination directory for immediate
// binding, or when create is true and the path does not yet exist, validates
// the path read-only against its nearest existing ancestor so preflight neither
// creates -o prematurely nor writes probe files into parent directories.
func PrepareContainer(path string, create bool) (*Dir, *DeferredTarget, error) {
	if path == "" {
		return nil, nil, ErrUnsafeNamespace
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Lstat(abs)
	if create && errors.Is(err, fs.ErrNotExist) {
		pending, preflightErr := preflightMissingDestination(abs, err)
		if preflightErr != nil {
			return nil, nil, preflightErr
		}
		return nil, pending, nil
	}
	if err != nil {
		if !create && errors.Is(err, fs.ErrNotExist) {
			return nil, nil, annotateNotExistAncestor(abs, err)
		}
		return nil, nil, err
	}
	existing, err := openExistingContainer(abs, info)
	if err != nil {
		return nil, nil, err
	}
	return existing, nil, nil
}

// preflightMissingDestination validates a missing destination read-only against
// its nearest existing ancestor without creating directories or writing probe
// scratch entries outside -o. Any symlink or junction on that ancestor is
// resolved once into the returned canonical ancestorPath and targetPath.
func preflightMissingDestination(abs string, missingErr error) (*DeferredTarget, error) {
	cur := abs
	var revSegments []string
	var info os.FileInfo
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, missingErr
		}
		revSegments = append(revSegments, filepath.Base(cur))
		cur = parent
		var err error
		info, err = os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		missingErr = err
	}
	resolved, ancestorID, err := preflightAncestorTarget(cur, info)
	if err != nil {
		return nil, err
	}
	segments := make([]string, len(revSegments))
	lastIdx := len(revSegments) - 1
	for i := range revSegments {
		seg := revSegments[lastIdx-i]
		if err := validateMissingContainerSegment(seg, i == lastIdx); err != nil {
			return nil, err
		}
		segments[i] = seg
	}
	targetPath := abs
	if resolved != cur {
		parts := make([]string, 0, len(segments)+1)
		parts = append(parts, resolved)
		parts = append(parts, segments...)
		targetPath = filepath.Join(parts...)
	}
	return &DeferredTarget{
		ancestorPath: resolved,
		ancestorID:   ancestorID,
		segments:     segments,
		targetPath:   targetPath,
	}, nil
}

func rejectDeferredLink(path string, info os.FileInfo) error {
	link, err := isDeferredLink(path, info)
	if err != nil {
		return errors.Join(ErrUnsafeNamespace, err)
	}
	if link {
		return errors.Join(ErrUnsafeNamespace, ErrDestinationChanged)
	}
	return nil
}

// verifyDeferredAncestor confirms the preflighted ancestor still resolves to
// the same non-link directory object before walking or creating deferred
// segments underneath it, preventing silent writes into an unmounted
// mountpoint or a recreated ancestor and rejecting newly planted symlinks or
// junctions.
func verifyDeferredAncestor(target *DeferredTarget) error {
	info, err := os.Lstat(target.ancestorPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return annotateNotExistAncestor(target.ancestorPath, err)
		}
		return err
	}
	if err := rejectDeferredLink(target.ancestorPath, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
	}
	return verifyDeferredAncestorIdentity(target.ancestorPath, info, target.ancestorID)
}

// ProbeExisting checks deferred segments with Lstat before opening the leaf
// no-follow, rejecting symlinks or junctions on any segment and rejecting all
// reparse points when opening the leaf container root. It returns
// (nil, false, nil) while any segment is still absent so operation lookup does
// not create -o prematurely.
func (t *DeferredTarget) ProbeExisting() (*Dir, bool, error) {
	return t.probeExistingWith(os.Lstat, openDirHandle)
}

func (t *DeferredTarget) probeExistingWith(
	lstat func(string) (os.FileInfo, error),
	openLeaf func(string) (*Dir, error),
) (*Dir, bool, error) {
	if err := verifyDeferredAncestor(t); err != nil {
		return nil, false, err
	}
	cur := t.ancestorPath
	for _, seg := range t.segments {
		cur = filepath.Join(cur, seg)
		info, err := lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if err := rejectDeferredLink(cur, info); err != nil {
			return nil, false, err
		}
		if !info.IsDir() {
			return nil, false, errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
		}
	}
	dir, err := openLeaf(t.targetPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, classifyDeferredLeafOpenError(t.targetPath, err)
	}
	return dir, true, nil
}

// Materialize creates missing segments one by one under ancestorPath using
// Mkdir/Lstat checks (rejecting symlinks and junctions on every segment) and a
// no-follow leaf open (rejecting all reparse points on the container root),
// returning the directories created by this call for immediate rollback if
// opening or capability certification fails.
func (t *DeferredTarget) Materialize() (*Dir, []string, error) {
	return t.materializeWith(ensureDeferredSegmentDir, openDirHandle)
}

func (t *DeferredTarget) materializeWith(
	ensureSegment func(string) (bool, error),
	openLeaf func(string) (*Dir, error),
) (*Dir, []string, error) {
	if err := verifyDeferredAncestor(t); err != nil {
		return nil, nil, err
	}
	var created []string
	cur := t.ancestorPath
	for _, seg := range t.segments {
		cur = filepath.Join(cur, seg)
		wasCreated, err := ensureSegment(cur)
		if err != nil {
			RemoveEmptyCreatedDirs(created)
			return nil, nil, err
		}
		if wasCreated {
			created = append(created, cur)
		}
	}
	dir, err := openLeaf(t.targetPath)
	if err != nil {
		err = classifyDeferredLeafOpenError(t.targetPath, err)
		RemoveEmptyCreatedDirs(created)
		return nil, nil, err
	}
	return dir, created, nil
}

func ensureDeferredSegmentDir(path string) (bool, error) {
	return ensureDeferredSegmentDirWith(path, os.Lstat)
}

func ensureDeferredSegmentDirWith(path string, lstat func(string) (os.FileInfo, error)) (bool, error) {
	for attempt := range 2 {
		err := os.Mkdir(path, publicDirMode)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			if errors.Is(err, fs.ErrNotExist) {
				return false, annotateNotExistAncestor(path, err)
			}
			return false, err
		}
		info, statErr := lstat(path)
		if errors.Is(statErr, fs.ErrNotExist) && attempt == 0 {
			continue
		}
		if statErr != nil {
			return false, statErr
		}
		if err := rejectDeferredLink(path, info); err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
		}
		return false, nil
	}
	return false, errors.Join(ErrUnsafeNamespace, ErrDestinationChanged)
}

// RemoveEmptyCreatedDirs rolls back empty directories freshly created during
// DeferredTarget.Materialize if segment creation, directory opening, or
// immediate capability certification fails, stopping at the first non-empty
// directory or non-directory replacement so external files and links stay
// untouched.
func RemoveEmptyCreatedDirs(paths []string) {
	for _, p := range slices.Backward(paths) {
		if err := removeEmptyDir(p); err != nil {
			return
		}
	}
}

// annotateNotExistAncestor distinguishes a non-directory ancestor from a
// genuinely missing path on Windows, where os.Lstat, os.Mkdir, and CreateFile
// return ERROR_PATH_NOT_FOUND (matching fs.ErrNotExist) rather than POSIX
// ENOTDIR when traversing beneath a regular file.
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

// IsWindowsReservedDeviceName reports whether name matches a DOS device name
// reserved on Windows (with or without an extension or trailing spaces before
// the first dot).
func IsWindowsReservedDeviceName(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	for _, prefix := range []string{"COM", "LPT"} {
		if suffix, ok := strings.CutPrefix(stem, prefix); ok &&
			(len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '9' ||
				suffix == "¹" || suffix == "²" || suffix == "³") {
			return true
		}
	}
	return false
}

// ProbeDestination verifies that the destination filesystem supports atomic
// no-replace file publication using a temporary scratch directory that is
// removed before returning.
func ProbeDestination(root *Dir) (caps Capabilities, resultErr error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return Capabilities{}, err
	}
	probeName := probePrefix + hex.EncodeToString(nonce[:])
	if err := MkdirChild(root, probeName, privateDirMode); err != nil {
		return Capabilities{}, fmt.Errorf("create destination probe: %w", err)
	}
	probeDir, err := OpenChildDir(root, probeName)
	if err != nil {
		_ = RemoveChild(root, probeName, true)
		return Capabilities{}, err
	}
	defer func() {
		_ = RemoveChild(probeDir, "src", false)
		_ = RemoveChild(probeDir, "existing", false)
		_ = RemoveChild(probeDir, "published", false)
		closeErr := probeDir.Close()
		removeErr := RemoveChild(root, probeName, true)
		resultErr = errors.Join(resultErr, closeErr, removeErr)
		if resultErr != nil {
			caps = Capabilities{}
		}
	}()

	src, err := OpenChildFile(probeDir, "src", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return Capabilities{}, err
	}
	stage := NewStagedFile(probeDir, "src", src)
	defer func() { resultErr = errors.Join(resultErr, stage.Close()) }()
	existing, err := OpenChildFile(probeDir, "existing", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return Capabilities{}, err
	}
	if err := existing.Close(); err != nil {
		return Capabilities{}, err
	}

	// Verify no-replace fails with collision when target exists.
	collisionErr := stage.Publish(probeDir, "existing")
	if errors.Is(collisionErr, ErrUnsupportedOutput) {
		return NewCapabilities(false, "unsafe-publication"), nil
	}
	if !errors.Is(collisionErr, ErrNamespaceCollision) && !errors.Is(collisionErr, fs.ErrExist) {
		if collisionErr == nil {
			return NewCapabilities(false, "unsafe-publication"), nil
		}
		return Capabilities{}, collisionErr
	}

	// Verify no-replace succeeds when target is absent.
	publishErr := stage.Publish(probeDir, "published")
	if errors.Is(publishErr, ErrUnsupportedOutput) {
		return NewCapabilities(false, "unsafe-publication"), nil
	}
	if publishErr != nil {
		return Capabilities{}, publishErr
	}

	return NewCapabilities(true, "none"), nil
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

// CreateLockFile binds a new lock to its owner's token so a later cleanup
// can distinguish the lock from a file that took its place.
func CreateLockFile(dir *Dir, name string, token []byte) (*FileLock, error) {
	f, err := OpenChildFile(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return nil, err
	}
	if _, err = f.Write(token); err == nil {
		var release func() error
		release, err = lockFile(f)
		if err == nil {
			return &FileLock{file: f, release: release}, nil
		}
	}
	return nil, errors.Join(err, UnlinkVerifiedFile(dir, name, f), f.Close())
}

// AcquireLockFile acquires a non-blocking exclusive file lock. Keeping all
// file lock acquisitions non-blocking guarantees deadlock-free ordering with
// blocking DirLock acquisitions.
func AcquireLockFile(dir *Dir, name string) (*FileLock, error) {
	f, err := OpenChildFile(dir, name, os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, err
	}
	release, err := lockFile(f)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &FileLock{file: f, release: release}, nil
}
