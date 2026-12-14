//go:build linux || darwin

package containerfs

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// APFS stores inode timestamps as signed 64-bit nanoseconds since the Unix
	// epoch, saturating future timespecs above math.MaxInt64 ns to
	// 2262-04-11T23:47:16.854775807Z rather than returning ERANGE.
	apfsMaxTimestampSec  = math.MaxInt64 / int64(time.Second)
	apfsMaxTimestampNsec = math.MaxInt64 % int64(time.Second)
)

func TestSetDirModifiedTimeStaysAnchoredPreservesAccessTimeAndAvoidsUnixNanoWrap(t *testing.T) {
	base := t.TempDir()
	origPath := filepath.Join(base, "target")
	movedPath := filepath.Join(base, "moved")
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	atime := time.Unix(1_600_000_000, 987_654_321)
	initial := time.Unix(1_600_000_010, 123_456_789)
	if err := os.Chtimes(origPath, atime, initial); err != nil {
		t.Fatal(err)
	}
	dir, err := OpenExistingContainer(origPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	var before unix.Stat_t
	if err := unix.Fstat(int(dir.handle.Fd()), &before); err != nil {
		t.Fatal(err)
	}

	// Move the open directory and place a decoy directory at its original path.
	if err := os.Rename(origPath, movedPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	replacementBefore, err := os.Stat(origPath)
	if err != nil {
		t.Fatal(err)
	}

	target := time.Unix(1_700_000_000, 123_456_789)
	if err := SetDirModifiedTime(dir, target); err != nil {
		t.Fatalf("SetDirModifiedTime: %v", err)
	}

	var after unix.Stat_t
	if err := unix.Fstat(int(dir.handle.Fd()), &after); err != nil {
		t.Fatal(err)
	}
	if int64(after.Mtim.Sec) != target.Unix() || int64(after.Mtim.Nsec) != int64(target.Nanosecond()) {
		t.Fatalf("directory mtime = %+v, want sec=%d nsec=%d", after.Mtim, target.Unix(), target.Nanosecond())
	}
	if after.Atim != before.Atim {
		t.Fatalf("directory mtime update changed atime: %+v -> %+v", before.Atim, after.Atim)
	}
	replacementAfter, err := os.Stat(origPath)
	if err != nil || !replacementAfter.ModTime().Equal(replacementBefore.ModTime()) {
		t.Fatalf("directory mtime update reached replacement: before=%v after=%v err=%v", replacementBefore.ModTime(), replacementAfter.ModTime(), err)
	}

	// Year 2300 exceeds time.Time.UnixNano (2262) while fitting ext4 (2446).
	// APFS saturates timestamps above math.MaxInt64 ns to 2262-04-11T23:47:16.854775807Z
	// rather than returning ERANGE. In both cases, ensure 64-bit timespec
	// targets never silently wrap through UnixNano() to a negative ~1715 date.
	if unsafe.Sizeof(unix.Timespec{}.Sec) < 8 {
		return
	}
	futureSec := time.Date(2300, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
	future := time.Unix(futureSec, 123_456_789)
	if err := SetDirModifiedTime(dir, future); err != nil {
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ERANGE) || errors.Is(err, unix.EOVERFLOW) {
			return
		}
		t.Fatalf("SetDirModifiedTime(2300): %v", err)
	}
	if err := unix.Fstat(int(dir.handle.Fd()), &after); err != nil {
		t.Fatal(err)
	}
	exact := int64(after.Mtim.Sec) == futureSec && int64(after.Mtim.Nsec) == 123_456_789
	apfsClamped := runtime.GOOS == "darwin" &&
		int64(after.Mtim.Sec) == apfsMaxTimestampSec &&
		int64(after.Mtim.Nsec) == apfsMaxTimestampNsec
	if !exact && !apfsClamped {
		t.Fatalf(
			"future directory mtime = %+v, want sec=%d nsec=123456789 (or Darwin APFS max sec=%d nsec=%d)",
			after.Mtim, futureSec, apfsMaxTimestampSec, apfsMaxTimestampNsec,
		)
	}
}

func TestDirectoryEntryMatchesSpellingStaysAnchoredAfterParentMoved(t *testing.T) {
	base := t.TempDir()
	origPath := filepath.Join(base, "parent")
	movedPath := filepath.Join(base, "moved-parent")
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "item.txt"), []byte("orig"), 0o600); err != nil {
		t.Fatal(err)
	}

	parent, err := OpenExistingContainer(origPath)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()

	var observed unix.Stat_t
	if err := unix.Fstatat(int(parent.handle.Fd()), "item.txt", &observed, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}

	// Move parent and install a decoy directory containing a different inode at
	// the stale parent.path so path-based os.Lstat would fail or mismatch.
	if err := os.Rename(origPath, movedPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "item.txt"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	var decoyStat unix.Stat_t
	if err := unix.Lstat(filepath.Join(origPath, "item.txt"), &decoyStat); err != nil {
		t.Fatal(err)
	}

	exact, err := directoryEntryMatchesSpelling(parent, "item.txt", observed)
	if err != nil || !exact {
		t.Fatalf("directoryEntryMatchesSpelling exact after move = (%t, %v), want (true, nil)", exact, err)
	}
	exact, err = directoryEntryMatchesSpelling(parent, "ITEM.TXT", observed)
	if err != nil || exact {
		t.Fatalf("directoryEntryMatchesSpelling wrong case = (%t, %v), want (false, nil)", exact, err)
	}
	exact, err = directoryEntryMatchesSpelling(parent, "item.txt", decoyStat)
	if exact || !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("directoryEntryMatchesSpelling mismatched inode = (%t, %v), want (false, ErrUnsafeNamespace)", exact, err)
	}
}
