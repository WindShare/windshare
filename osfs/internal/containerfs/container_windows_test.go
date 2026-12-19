//go:build windows

package containerfs

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"golang.org/x/sys/windows"
)

func createWindowsJunction(t *testing.T, link, target string) {
	t.Helper()
	out, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J %q %q: %v (%s)", link, target, err, strings.TrimSpace(string(out)))
	}
	t.Cleanup(func() { _ = os.Remove(link) })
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

func TestWindowsCreateFilePathAndNormalizeFinalPath(t *testing.T) {
	longSeg := strings.Repeat("a", 70)
	longDrive := filepath.Join(`C:\base`, longSeg, longSeg, longSeg, longSeg)
	if len(longDrive) < windowsMaxShortDirPath {
		t.Fatalf("expected longDrive >= %d chars, got %d", windowsMaxShortDirPath, len(longDrive))
	}
	longUNC := `\\server\share\` + strings.Join([]string{longSeg, longSeg, longSeg, longSeg}, `\`)
	longUNCSlash := `//server/share/` + strings.Join([]string{longSeg, longSeg, longSeg, longSeg}, `/`)
	longDevice := `\\.\pipe\` + strings.Join([]string{longSeg, longSeg, longSeg, longSeg}, `\`)
	longVolume := `\\?\Volume{11111111-1111-1111-1111-111111111111}\` + strings.Join([]string{longSeg, longSeg, longSeg, longSeg}, `\`)

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "short drive unchanged", in: `C:\tmp\dest`, want: `C:\tmp\dest`},
		{name: "short trailing dot unchanged", in: `C:\tmp\dest.`, want: `C:\tmp\dest.`},
		{name: "short UNC unchanged", in: `\\server\share\dest`, want: `\\server\share\dest`},
		{name: "already extended drive unchanged", in: linkresolve.WindowsExtendedPrefix + longDrive, want: linkresolve.WindowsExtendedPrefix + longDrive},
		{name: "already extended forward slash unchanged", in: `//?/C:/already/extended`, want: `//?/C:/already/extended`},
		{name: "already NT namespace unchanged", in: linkresolve.WindowsNTNamespacePrefix + longDrive, want: linkresolve.WindowsNTNamespacePrefix + longDrive},
		{name: "already volume GUID unchanged", in: longVolume, want: longVolume},
		{name: "short device path unchanged", in: `\\.\NUL`, want: `\\.\NUL`},
		{name: "long device path unchanged", in: longDevice, want: longDevice},
		{name: "long drive gains extended prefix", in: longDrive, want: linkresolve.WindowsExtendedPrefix + longDrive},
		{name: "long drive trailing dot canonicalized", in: longDrive + ".", want: linkresolve.WindowsExtendedPrefix + longDrive},
		{name: "long UNC gains extended UNC prefix", in: longUNC, want: linkresolve.WindowsExtendedUNCPrefix + strings.TrimPrefix(longUNC, `\\`)},
		{name: "long forward slash UNC normalized", in: longUNCSlash, want: linkresolve.WindowsExtendedUNCPrefix + strings.TrimPrefix(longUNC, `\\`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := windowsCreateFilePath(tc.in)
			if err != nil {
				t.Fatalf("windowsCreateFilePath(%q) unexpected err: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("windowsCreateFilePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "short drive", in: `\\?\C:\dir`, want: `C:\dir`},
		{name: "long drive", in: linkresolve.WindowsExtendedPrefix + longDrive, want: longDrive},
		{name: "short UNC", in: `\\?\UNC\server\share\dir`, want: `\\server\share\dir`},
		{name: "long UNC", in: linkresolve.WindowsExtendedUNCPrefix + strings.TrimPrefix(longUNC, `\\`), want: longUNC},
		{name: "volume GUID preserved", in: longVolume, want: longVolume},
	} {
		t.Run("normalize/"+tc.name, func(t *testing.T) {
			if got := linkresolve.NormalizeWindowsFinalPath(tc.in); got != tc.want {
				t.Fatalf("NormalizeWindowsFinalPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestWindowsLongPathJunctionTagAndResolution(t *testing.T) {
	base := t.TempDir()
	seg := strings.Repeat("d", 60)
	longParent := filepath.Join(base, seg, seg, seg, seg)
	longDest := filepath.Join(longParent, "destination-root")
	if len(longDest) <= 260 {
		t.Fatalf("expected longDest > 260 chars, got %d", len(longDest))
	}
	if err := os.MkdirAll(longDest, 0o755); err != nil {
		t.Fatal(err)
	}
	longLink := filepath.Join(longParent, "long-junction-link")
	createWindowsJunction(t, linkresolve.WindowsExtendedPrefix+longLink, linkresolve.WindowsExtendedPrefix+longDest)

	tag, err := windowsReparseTag(longLink)
	if err != nil || tag != windows.IO_REPARSE_TAG_MOUNT_POINT {
		t.Fatalf("windowsReparseTag(longLink) = (0x%x, %v), want IO_REPARSE_TAG_MOUNT_POINT", tag, err)
	}
	resolved, err := windowsResolvedDirectoryPath(longLink, windowsTargetRejectAllReparse)
	if err != nil || strings.HasPrefix(resolved, linkresolve.WindowsExtendedPrefix) {
		t.Fatalf("windowsResolvedDirectoryPath(longLink) = (%q, %v)", resolved, err)
	}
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

func TestWindowsPreflightAncestorCloudPlaceholderAndIdentity(t *testing.T) {
	base := t.TempDir()
	cloudDir := filepath.Join(base, "cloud-ancestor")
	if err := os.Mkdir(cloudDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resolvedCloud, cloudID, err := preflightAncestorTarget(cloudDir, stubWindowsReparseInfo{name: "cloud-ancestor", dir: true})
	if err != nil || resolvedCloud != cloudDir || !cloudID.valid {
		t.Fatalf("preflightAncestorTarget(cloud dir) = (%q, %+v, %v), want (%q, valid, nil)", resolvedCloud, cloudID, err, cloudDir)
	}
	if err := verifyDeferredAncestorIdentity(cloudDir, nil, ancestorIdentity{}); err != nil {
		t.Fatalf("verifyDeferredAncestorIdentity(zero/virtual fs) = %v, want nil", err)
	}
	wrongVolume := cloudID
	wrongVolume.volumeSerial ^= 1
	if err := verifyDeferredAncestorIdentity(cloudDir, nil, wrongVolume); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("verifyDeferredAncestorIdentity(mismatched volume) = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	}
	if _, _, err := preflightAncestorTarget(cloudDir, stubWindowsReparseInfo{name: "cloud-file", dir: false}); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("preflightAncestorTarget(cloud file) = %v, want ErrNotDirectory", err)
	}
	if err := rejectDeferredLink(cloudDir, stubWindowsReparseInfo{name: "cloud-dir", dir: true}); err != nil {
		t.Fatalf("rejectDeferredLink(non-link reparse dir) = %v, want nil", err)
	}
	junctionTarget := filepath.Join(base, "junction-target")
	if err := os.Mkdir(junctionTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	junctionLink := filepath.Join(base, "junction-seg")
	createWindowsJunction(t, junctionLink, junctionTarget)
	junctionInfo, err := os.Lstat(junctionLink)
	if err != nil {
		t.Fatal(err)
	}
	if err := rejectDeferredLink(junctionLink, junctionInfo); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, ErrDestinationChanged) {
		t.Fatalf("rejectDeferredLink(junction) = %v, want ErrUnsafeNamespace + ErrDestinationChanged", err)
	}
}

func TestWindowsTargetReparsePolicyDecouplesAncestorAndContainerRoot(t *testing.T) {
	const testCloudReparseTag uint32 = 0x9000301A

	t.Run("handle attribute validation", func(t *testing.T) {
		tagQueried := false
		noTagQuery := func() (uint32, error) {
			tagQueried = true
			return 0, errors.New("unexpected tag query")
		}
		if err := validateWindowsResolvedHandleAttrs(windows.FILE_ATTRIBUTE_DIRECTORY, noTagQuery, windowsTargetRejectAllReparse); err != nil {
			t.Fatalf("plain dir reject-all = %v, want nil", err)
		}
		if err := validateWindowsResolvedHandleAttrs(windows.FILE_ATTRIBUTE_DIRECTORY, noTagQuery, windowsTargetAllowNonLinkDirReparse); err != nil {
			t.Fatalf("plain dir allow-non-link = %v, want nil", err)
		}
		if tagQueried {
			t.Fatal("expected plain directories to skip FileAttributeTagInfo queries")
		}

		if err := validateWindowsResolvedHandleAttrs(windows.FILE_ATTRIBUTE_ARCHIVE, noTagQuery, windowsTargetAllowNonLinkDirReparse); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("non-dir = %v, want ErrUnsafeNamespace", err)
		}

		reparseDirAttrs := uint32(windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT)
		if err := validateWindowsResolvedHandleAttrs(reparseDirAttrs, noTagQuery, windowsTargetRejectAllReparse); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("reparse dir under reject-all = %v, want ErrUnsafeNamespace", err)
		}
		if tagQueried {
			t.Fatal("expected reject-all policy to reject reparse dir without querying tag")
		}

		if err := validateWindowsResolvedHandleAttrs(reparseDirAttrs, func() (uint32, error) { return testCloudReparseTag, nil }, windowsTargetAllowNonLinkDirReparse); err != nil {
			t.Fatalf("cloud reparse dir under allow-non-link = %v, want nil", err)
		}
		for _, linkTag := range []uint32{windows.IO_REPARSE_TAG_SYMLINK, windows.IO_REPARSE_TAG_MOUNT_POINT} {
			if err := validateWindowsResolvedHandleAttrs(reparseDirAttrs, func() (uint32, error) { return linkTag, nil }, windowsTargetAllowNonLinkDirReparse); !errors.Is(err, ErrUnsafeNamespace) {
				t.Fatalf("link reparse tag 0x%x under allow-non-link = %v, want ErrUnsafeNamespace", linkTag, err)
			}
		}
		tagErr := errors.New("tag query failed")
		if err := validateWindowsResolvedHandleAttrs(reparseDirAttrs, func() (uint32, error) { return 0, tagErr }, windowsTargetAllowNonLinkDirReparse); !errors.Is(err, ErrUnsafeNamespace) || !errors.Is(err, tagErr) {
			t.Fatalf("tag query failure = %v, want ErrUnsafeNamespace wrapping tagErr", err)
		}
	})

	t.Run("junction targeting non-link reparse directory", func(t *testing.T) {
		base := t.TempDir()
		cloudTarget := filepath.Join(base, "cloud-target")
		if err := os.Mkdir(cloudTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		realTargetInfo, err := os.Lstat(cloudTarget)
		if err != nil {
			t.Fatal(err)
		}
		junction := filepath.Join(base, "work-junction")
		createWindowsJunction(t, junction, cloudTarget)
		junctionInfo, err := os.Lstat(junction)
		if err != nil {
			t.Fatal(err)
		}

		ops := defaultWindowsResolveOps(os.Stat)
		ops.lstat = func(p string) (os.FileInfo, error) {
			info, err := os.Lstat(p)
			if err == nil && os.SameFile(info, realTargetInfo) {
				return stubWindowsReparseInfo{name: filepath.Base(cloudTarget), dir: true}, nil
			}
			return info, err
		}
		ops.sameFile = func(fi1, fi2 os.FileInfo) bool {
			if _, ok := fi2.(stubWindowsReparseInfo); ok {
				return os.SameFile(fi1, realTargetInfo)
			}
			return os.SameFile(fi1, fi2)
		}

		resolved, _, err := resolveWindowsDirectoryTargetWith(junction, junctionInfo, windowsTargetAllowNonLinkDirReparse, ops)
		if err != nil {
			t.Fatalf("ancestor policy for junction -> cloud dir = %v, want nil", err)
		}
		resolvedInfo, err := os.Lstat(resolved)
		if err != nil || !os.SameFile(realTargetInfo, resolvedInfo) {
			t.Fatalf("resolved %q does not match cloudTarget %q (err=%v)", resolved, cloudTarget, err)
		}

		if _, _, err := resolveWindowsDirectoryTargetWith(junction, junctionInfo, windowsTargetRejectAllReparse, ops); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("container root policy for junction -> cloud dir = %v, want ErrUnsafeNamespace", err)
		}

		racedOps := ops
		racedOps.isLink = func(p string, info os.FileInfo) (bool, error) {
			if _, ok := info.(stubWindowsReparseInfo); ok {
				return true, nil
			}
			return isWindowsContainerLink(p, info)
		}
		if _, _, err := resolveWindowsDirectoryTargetWith(junction, junctionInfo, windowsTargetAllowNonLinkDirReparse, racedOps); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("ancestor policy when resolved target became link = %v, want ErrUnsafeNamespace", err)
		}
	})
}

func TestWindowsDeferredNonLinkReparseIntermediateAndLeaf(t *testing.T) {
	t.Run("intermediate non-link reparse dir allowed in probe and materialize", func(t *testing.T) {
		base := t.TempDir()
		mid := filepath.Join(base, "cloud-mid")
		leaf := filepath.Join(mid, "leaf")
		_, pending, err := PrepareContainer(leaf, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		if err := os.Mkdir(mid, 0o755); err != nil {
			t.Fatal(err)
		}
		cloudMidLstat := func(p string) (os.FileInfo, error) {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(mid)) {
				return stubWindowsReparseInfo{name: "cloud-mid", dir: true}, nil
			}
			return os.Lstat(p)
		}

		probed, exists, err := pending.probeExistingWith(cloudMidLstat, openDirHandle)
		if probed != nil {
			_ = probed.Close()
		}
		if err != nil || exists {
			t.Fatalf("probeExistingWith(cloud mid, missing leaf) = (%v, %t, %v), want (nil, false, nil)", probed, exists, err)
		}

		dir, created, err := pending.materializeWith(func(p string) (bool, error) {
			return ensureDeferredSegmentDirWith(p, cloudMidLstat)
		}, openDirHandle)
		if err != nil {
			t.Fatalf("materializeWith(cloud mid) failed: %v", err)
		}
		if err := dir.Close(); err != nil {
			t.Fatal(err)
		}
		if len(created) != 1 || !strings.EqualFold(filepath.Clean(created[0]), filepath.Clean(leaf)) {
			t.Fatalf("created = %v, want only [%s]", created, leaf)
		}
		requireDirectory(t, leaf)
	})

	t.Run("leaf non-link reparse dir rejected as plain ErrUnsafeNamespace", func(t *testing.T) {
		base := t.TempDir()
		mid := filepath.Join(base, "mid")
		leaf := filepath.Join(mid, "cloud-leaf")
		_, pending, err := PrepareContainer(leaf, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		if err := os.MkdirAll(leaf, 0o755); err != nil {
			t.Fatal(err)
		}
		cloudLeafLstat := func(p string) (os.FileInfo, error) {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(leaf)) {
				return stubWindowsReparseInfo{name: "cloud-leaf", dir: true}, nil
			}
			return os.Lstat(p)
		}
		rejectReparseLeaf := func(string) (*Dir, error) {
			return nil, ErrUnsafeNamespace
		}

		probed, exists, probeErr := pending.probeExistingWith(cloudLeafLstat, rejectReparseLeaf)
		if probed != nil {
			_ = probed.Close()
		}
		if exists || !errors.Is(probeErr, ErrUnsafeNamespace) || errors.Is(probeErr, ErrDestinationChanged) || errors.Is(probeErr, ErrNotDirectory) {
			t.Fatalf("probeExistingWith(cloud leaf) = (%t, %v), want plain ErrUnsafeNamespace", exists, probeErr)
		}

		dir, _, matErr := pending.materializeWith(func(p string) (bool, error) {
			return ensureDeferredSegmentDirWith(p, cloudLeafLstat)
		}, rejectReparseLeaf)
		if dir != nil {
			_ = dir.Close()
		}
		if !errors.Is(matErr, ErrUnsafeNamespace) || errors.Is(matErr, ErrDestinationChanged) || errors.Is(matErr, ErrNotDirectory) {
			t.Fatalf("materializeWith(cloud leaf) = %v, want plain ErrUnsafeNamespace", matErr)
		}
		requireDirectory(t, leaf)
	})

	t.Run("intermediate non-link reparse file rejected as ErrNotDirectory", func(t *testing.T) {
		base := t.TempDir()
		mid := filepath.Join(base, "cloud-file")
		leaf := filepath.Join(mid, "leaf")
		_, pending, err := PrepareContainer(leaf, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		if err := os.WriteFile(mid, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		cloudFileLstat := func(p string) (os.FileInfo, error) {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(mid)) {
				return stubWindowsReparseInfo{name: "cloud-file", dir: false}, nil
			}
			return os.Lstat(p)
		}

		_, _, probeErr := pending.probeExistingWith(cloudFileLstat, openDirHandle)
		if !errors.Is(probeErr, ErrUnsafeNamespace) || !errors.Is(probeErr, ErrNotDirectory) || errors.Is(probeErr, ErrDestinationChanged) {
			t.Fatalf("probeExistingWith(cloud file) = %v, want ErrUnsafeNamespace + ErrNotDirectory", probeErr)
		}
		_, _, matErr := pending.materializeWith(func(p string) (bool, error) {
			return ensureDeferredSegmentDirWith(p, cloudFileLstat)
		}, openDirHandle)
		if !errors.Is(matErr, ErrUnsafeNamespace) || !errors.Is(matErr, ErrNotDirectory) || errors.Is(matErr, ErrDestinationChanged) {
			t.Fatalf("materializeWith(cloud file) = %v, want ErrUnsafeNamespace + ErrNotDirectory", matErr)
		}
	})
}

func TestWindowsDeferredRollbackPreservesJunction(t *testing.T) {
	replaceWithJunction := func(t *testing.T, base, dirPath, target string) {
		t.Helper()
		displaced := filepath.Join(base, "displaced-"+filepath.Base(dirPath))
		if err := os.Rename(dirPath, displaced); err != nil {
			t.Fatalf("rename %q aside: %v", dirPath, err)
		}
		createWindowsJunction(t, dirPath, target)
	}
	requireJunctionAndTarget := func(t *testing.T, linkPath, target string) {
		t.Helper()
		info, err := os.Lstat(linkPath)
		if err != nil || !isWindowsReparsePoint(info) {
			t.Fatalf("%s: want junction preserved, got info=%v err=%v", linkPath, info, err)
		}
		requireDirectory(t, target)
	}

	t.Run("subsequent segment mkdir failure preserves junction", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "dangling-junction-target")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "n", "a", "b")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		mid := filepath.Join(base, "n", "a")
		leaf := filepath.Join(mid, "b")
		dir, _, matErr := pending.materializeWith(func(path string) (bool, error) {
			if path == leaf {
				replaceWithJunction(t, base, mid, target)
				if rmErr := os.Remove(target); rmErr != nil {
					t.Fatalf("remove junction target to make it dangling: %v", rmErr)
				}
			}
			return ensureDeferredSegmentDir(path)
		}, openDirHandle)
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil {
			t.Fatal("expected subsequent segment mkdir to fail after intermediate junction replacement")
		}
		info, statErr := os.Lstat(mid)
		if statErr != nil || !isWindowsReparsePoint(info) {
			t.Fatalf("%s: want dangling junction preserved, got info=%v err=%v", mid, info, statErr)
		}
		requireDirectory(t, filepath.Join(base, "n"))
	})

	t.Run("openDirHandle failure preserves junction", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "external-empty")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "n", "a")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		dir, _, matErr := pending.materializeWith(ensureDeferredSegmentDir, func(path string) (*Dir, error) {
			replaceWithJunction(t, base, path, target)
			return openDirHandle(path)
		})
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil || !errors.Is(matErr, ErrDestinationChanged) {
			t.Fatalf("materializeWith after leaf became junction = %v, want ErrDestinationChanged", matErr)
		}
		requireJunctionAndTarget(t, root, target)
		requireDirectory(t, filepath.Join(base, "n"))
	})
}

func TestWindowsValidateMissingContainerSegmentAndAncestorTrailingDotsSpaces(t *testing.T) {
	// Leaf segments allow Win32 trailing dot/space normalization on non-empty stems,
	// whereas intermediate segments must reject trailing dots/spaces up front.
	for _, leaf := range []string{"leaf.", "leaf..", "leaf ", "leaf. "} {
		if err := validateMissingContainerSegment(leaf, true); err != nil {
			t.Fatalf("validateMissingContainerSegment(%q, isLeaf=true) = %v, want nil", leaf, err)
		}
		if err := validateMissingContainerSegment(leaf, false); !errors.Is(err, ErrNameRejected) {
			t.Fatalf("validateMissingContainerSegment(%q, isLeaf=false) = %v, want ErrNameRejected", leaf, err)
		}
	}

	base := t.TempDir()
	existDir := filepath.Join(base, "exist")
	if err := os.Mkdir(existDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Single trailing dot in an intermediate segment is normalized by Win32
	// GetFullPathNameW inside filepath.Abs and stays allowed.
	if _, pending, err := PrepareContainer(filepath.Join(base, "single-dot.", "leaf"), true); err != nil || pending == nil {
		t.Fatalf("PrepareContainer(single-dot./leaf) = (%v, %v), want deferred target", pending, err)
	}
	if _, pending, err := PrepareContainer(filepath.Join(base, "exist.", "leaf"), true); err != nil || pending == nil {
		t.Fatalf("PrepareContainer(exist./leaf) = (%v, %v), want deferred target", pending, err)
	}

	// Multi-dot and trailing-space intermediate segments survive filepath.Abs
	// and fail later in Win32 CreateDirectory; preflight must reject them before
	// connecting, both when missing and when aliasing an existing directory.
	for _, rel := range []string{
		filepath.Join("missing..", "leaf"),
		filepath.Join("missing ", "leaf"),
		filepath.Join("missing. ", "leaf"),
		filepath.Join("never", "mid..", "leaf"),
		filepath.Join("never", "mid ", "leaf"),
		filepath.Join("exist..", "leaf"),
		filepath.Join("exist ", "leaf"),
		filepath.Join("exist. ", "leaf"),
		filepath.Join("exist ", "sub", "leaf"),
	} {
		dir, pending, err := PrepareContainer(filepath.Join(base, rel), true)
		if dir != nil {
			_ = dir.Close()
		}
		if pending != nil || !errors.Is(err, ErrNameRejected) || !IsInvalidPathError(err) {
			t.Fatalf("PrepareContainer(%q) = (dir=%v pending=%v err=%v), want ErrNameRejected/invalid_path", rel, dir, pending, err)
		}
	}
}

func TestWindowsDeferredRollbackRemovesEmptyDirWithShareDeleteReader(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "n", "a", "b")
	_, pending, err := PrepareContainer(root, true)
	if err != nil || pending == nil {
		t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
	}
	dir, created, err := pending.Materialize()
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	// Hold a FILE_SHARE_DELETE handle on the deepest freshly created directory
	// (simulating an AV/indexer scan) while rolling back the created tree.
	holder, err := windowsOpenExisting(root, windows.FILE_READ_ATTRIBUTES, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		t.Fatalf("open share-delete holder: %v", err)
	}
	defer windows.CloseHandle(holder)

	RemoveEmptyCreatedDirs(created)

	// On NTFS (supporting POSIX delete semantics), removing "b" unlinks it
	// immediately so newly created empty parents "a" and "n" also roll back.
	if _, err := os.Lstat(filepath.Join(base, "n")); !errors.Is(err, fs.ErrNotExist) {
		if fsType, fsErr := windowsVolumeType(holder); fsErr == nil && !strings.EqualFold(fsType, "NTFS") {
			t.Skipf("non-NTFS filesystem %q lacks POSIX delete semantics", fsType)
		}
		t.Fatalf("rollback left newly created ancestor %q while child had FILE_SHARE_DELETE handle: err=%v", filepath.Join(base, "n"), err)
	}
}
