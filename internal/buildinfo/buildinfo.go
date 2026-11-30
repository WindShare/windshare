// Package buildinfo resolves and formats canonical build identity metadata for
// WindShare Go binaries, matching the release and commit contract used by wsrelay.
package buildinfo

import (
	"errors"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	// LinkerPackage is the Go import path that owns the -ldflags -X stamp symbols.
	LinkerPackage = "github.com/windshare/windshare/internal/buildinfo"
	// CommitHexLength is the exact length of a canonical lowercase Git SHA-1.
	CommitHexLength = 40
	// MaxReleaseLength bounds canonical semantic release tags (vX.Y.Z).
	MaxReleaseLength = 64
	// UnstampedLabel is displayed when a binary has neither linker-stamped nor
	// embedded Git VCS identity.
	UnstampedLabel = "unstamped"

	vcsKindGit = "git"
)

var (
	// ErrInvalidCommit reports a missing or malformed 40-character lowercase hex SHA.
	ErrInvalidCommit = errors.New("build commit must be a 40-character lowercase hex SHA")
	// ErrInvalidRelease reports a non-canonical release tag.
	ErrInvalidRelease = errors.New("build release must have the form vX.Y.Z without leading zeroes")
	// ErrDirtyRelease reports an attempt to stamp a release build as dirty.
	ErrDirtyRelease = errors.New("release build cannot be marked dirty")
	// ErrInvalidDirty reports an unrecognized dirty flag spelling.
	ErrInvalidDirty = errors.New("build dirty flag must be true, false, 1, or 0")
)

// Linker-injected build identity values populated via -ldflags -X.
// Keeping these unexported prevents runtime mutation while still allowing
// cmd/link to stamp release and source builds.
var (
	release string
	commit  string
	dirty   string
)

// Kind distinguishes release, revision, and unstamped binaries.
type Kind uint8

const (
	KindUnstamped Kind = iota
	KindRevision
	KindRelease
)

// Explicit holds raw linker-stamped build identity strings.
type Explicit struct {
	Release string
	Commit  string
	Dirty   string
}

// Info represents a validated binary build identity.
//
// Release builds always carry both a canonical vX.Y.Z tag and a 40-character
// lowercase Git SHA and are never dirty. Revision builds carry a commit SHA
// and a dirty bit. Unstamped builds carry neither.
type Info struct {
	kind    Kind
	release string
	commit  string
	dirty   bool
}

// Kind returns the build identity classification.
func (info Info) Kind() Kind { return info.kind }

// Release returns the canonical vX.Y.Z release tag for release builds, or "".
func (info Info) Release() string { return info.release }

// Commit returns the 40-character lowercase Git SHA for stamped builds, or "".
func (info Info) Commit() string { return info.commit }

// Dirty reports whether a revision build had uncommitted changes.
func (info Info) Dirty() bool { return info.dirty }

// Stamped reports whether the binary carries a validated build identity.
func (info Info) Stamped() bool { return info.kind != KindUnstamped }

// String formats the build identity without a program prefix.
func (info Info) String() string {
	switch info.kind {
	case KindRelease:
		return info.release + " (" + info.commit + ")"
	case KindRevision:
		if info.dirty {
			return info.commit + "-dirty"
		}
		return info.commit
	default:
		return UnstampedLabel
	}
}

// FormatLine formats the CLI version line ("<program> <identity>").
func (info Info) FormatLine(program string) string {
	if program == "" {
		return info.String()
	}
	return program + " " + info.String()
}

// LDFlags formats the go build -ldflags -X argument that stamps this validated
// build identity into a binary, or "" for an unstamped Info.
func (info Info) LDFlags() string {
	switch info.kind {
	case KindRelease:
		return "-X " + LinkerPackage + ".release=" + info.release +
			" -X " + LinkerPackage + ".commit=" + info.commit +
			" -X " + LinkerPackage + ".dirty=false"
	case KindRevision:
		dirtyValue := "false"
		if info.dirty {
			dirtyValue = "true"
		}
		return "-X " + LinkerPackage + ".commit=" + info.commit +
			" -X " + LinkerPackage + ".dirty=" + dirtyValue
	default:
		return ""
	}
}

// Current resolves the running binary's build identity, preferring explicit
// linker stamps over Go's embedded VCS metadata.
func Current() Info {
	bi, _ := debug.ReadBuildInfo()
	return Resolve(Explicit{Release: release, Commit: commit, Dirty: dirty}, bi)
}

// Resolve computes the validated build identity from explicit linker values
// and Go's runtime/debug.BuildInfo.
//
// When any explicit value is present, it takes full authority without falling
// back to ambient VCS metadata so a malformed explicit stamp never silently
// reports a different revision.
func Resolve(explicit Explicit, bi *debug.BuildInfo) Info {
	trimmed := Explicit{
		Release: strings.TrimSpace(explicit.Release),
		Commit:  strings.TrimSpace(explicit.Commit),
		Dirty:   strings.TrimSpace(explicit.Dirty),
	}
	if trimmed.Release != "" || trimmed.Commit != "" || trimmed.Dirty != "" {
		info, err := ParseExplicit(trimmed)
		if err != nil {
			return Info{}
		}
		return info
	}
	return FromBuildInfo(bi)
}

// ParseExplicit validates raw linker-stamped build strings.
func ParseExplicit(explicit Explicit) (Info, error) {
	releaseTag := strings.TrimSpace(explicit.Release)
	commitSHA := strings.TrimSpace(explicit.Commit)
	rawDirty := strings.TrimSpace(explicit.Dirty)
	if releaseTag == "" && commitSHA == "" && rawDirty == "" {
		return Info{}, nil
	}
	isDirty, err := parseDirtyFlag(rawDirty)
	if err != nil {
		return Info{}, err
	}
	return FromParts(releaseTag, commitSHA, isDirty)
}

// FromParts constructs a validated build identity from typed parts.
func FromParts(releaseTag, commitSHA string, isDirty bool) (Info, error) {
	if !IsValidCommit(commitSHA) {
		return Info{}, ErrInvalidCommit
	}
	if releaseTag != "" {
		if !IsValidRelease(releaseTag) {
			return Info{}, ErrInvalidRelease
		}
		if isDirty {
			return Info{}, ErrDirtyRelease
		}
		return Info{
			kind:    KindRelease,
			release: releaseTag,
			commit:  commitSHA,
		}, nil
	}
	return Info{
		kind:   KindRevision,
		commit: commitSHA,
		dirty:  isDirty,
	}, nil
}

// FromBuildInfo extracts a Git revision identity from Go's embedded BuildInfo.
func FromBuildInfo(bi *debug.BuildInfo) Info {
	if bi == nil {
		return Info{}
	}
	var vcsKind, revision, modified string
	for _, setting := range bi.Settings {
		switch setting.Key {
		case "vcs":
			vcsKind = setting.Value
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value
		}
	}
	if vcsKind != vcsKindGit || !IsValidCommit(revision) {
		return Info{}
	}
	var isDirty bool
	switch modified {
	case "", "false":
		isDirty = false
	case "true":
		isDirty = true
	default:
		return Info{}
	}
	return Info{
		kind:   KindRevision,
		commit: revision,
		dirty:  isDirty,
	}
}

// IsValidCommit reports whether value is a 40-character lowercase hex SHA.
func IsValidCommit(value string) bool {
	if len(value) != CommitHexLength {
		return false
	}
	for i := range len(value) {
		b := value[i]
		isDigit := b >= '0' && b <= '9'
		isLowerHex := b >= 'a' && b <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}
	return true
}

// IsValidRelease reports whether value is a canonical vX.Y.Z release tag
// without leading zeroes, prerelease/build suffixes, or uint64 overflow.
func IsValidRelease(value string) bool {
	if len(value) > MaxReleaseLength {
		return false
	}
	rest, ok := strings.CutPrefix(value, "v")
	if !ok {
		return false
	}
	major, rest, ok := strings.Cut(rest, ".")
	if !ok {
		return false
	}
	minor, patch, ok := strings.Cut(rest, ".")
	if !ok || strings.ContainsRune(patch, '.') {
		return false
	}
	return isCanonicalUint64(major) && isCanonicalUint64(minor) && isCanonicalUint64(patch)
}

func isCanonicalUint64(part string) bool {
	if part == "" || (len(part) > 1 && part[0] == '0') {
		return false
	}
	for i := range len(part) {
		if part[i] < '0' || part[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseUint(part, 10, 64)
	return err == nil
}

func parseDirtyFlag(raw string) (bool, error) {
	switch raw {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, ErrInvalidDirty
	}
}
