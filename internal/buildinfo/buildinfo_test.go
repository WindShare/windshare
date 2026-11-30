package buildinfo

import (
	"errors"
	"runtime/debug"
	"strings"
	"testing"
)

const sampleCommit = "0123456789abcdef0123456789abcdef01234567"

func TestCommitValidation(t *testing.T) {
	t.Parallel()
	valid := []string{
		sampleCommit,
		strings.Repeat("0", CommitHexLength),
		strings.Repeat("f", CommitHexLength),
	}
	for _, value := range valid {
		if !IsValidCommit(value) {
			t.Fatalf("IsValidCommit(%q) = false, want true", value)
		}
	}
	invalid := []string{
		"",
		sampleCommit[:39],
		sampleCommit + "0",
		strings.ToUpper(sampleCommit),
		"g" + sampleCommit[1:],
		"not-a-sha",
	}
	for _, value := range invalid {
		if IsValidCommit(value) {
			t.Fatalf("IsValidCommit(%q) = true, want false", value)
		}
	}
}

func TestReleaseValidationMatchesCanonicalContract(t *testing.T) {
	t.Parallel()
	valid := []string{
		"v0.0.0",
		"v0.1.8",
		"v1.23.456",
		"v18446744073709551615.0.0",
		"v0.18446744073709551615.18446744073709551615",
		"v18446744073709551615.18446744073709551615.18446744073709551615",
	}
	for _, value := range valid {
		if !IsValidRelease(value) {
			t.Fatalf("IsValidRelease(%q) = false, want true", value)
		}
	}
	invalid := []string{
		"",
		"0.1.8",
		"V0.1.8",
		"v0.1",
		"v0.1.8.0",
		"v01.2.3",
		"v1.02.3",
		"v1.2.03",
		"v0.1.8-rc.1",
		"v0.1.8+meta",
		"v1.2.-3",
		"v1.2.+3",
		"v18446744073709551616.0.0",
		"v" + strings.Repeat("9", 21) + ".0.0",
		"v" + strings.Repeat("9", MaxReleaseLength) + ".0.0",
	}
	for _, value := range invalid {
		if IsValidRelease(value) {
			t.Fatalf("IsValidRelease(%q) = true, want false", value)
		}
	}
}

func TestFromPartsAndParseExplicit(t *testing.T) {
	t.Parallel()

	t.Run("release build", func(t *testing.T) {
		t.Parallel()
		info, err := ParseExplicit(Explicit{Release: " v0.1.8 ", Commit: " " + sampleCommit + " ", Dirty: "false"})
		if err != nil {
			t.Fatalf("ParseExplicit error = %v", err)
		}
		if info.Kind() != KindRelease || !info.Stamped() || info.Release() != "v0.1.8" || info.Commit() != sampleCommit || info.Dirty() {
			t.Fatalf("unexpected release info: %+v", info)
		}
		if got := info.String(); got != "v0.1.8 ("+sampleCommit+")" {
			t.Fatalf("String() = %q", got)
		}
		if got := info.FormatLine("wind"); got != "wind v0.1.8 ("+sampleCommit+")" {
			t.Fatalf("FormatLine() = %q", got)
		}
		wantLDFlags := "-X " + LinkerPackage + ".release=v0.1.8 -X " + LinkerPackage + ".commit=" + sampleCommit + " -X " + LinkerPackage + ".dirty=false"
		if got := info.LDFlags(); got != wantLDFlags {
			t.Fatalf("LDFlags() = %q, want %q", got, wantLDFlags)
		}
	})

	t.Run("clean revision build", func(t *testing.T) {
		t.Parallel()
		info, err := ParseExplicit(Explicit{Commit: sampleCommit, Dirty: "0"})
		if err != nil {
			t.Fatalf("ParseExplicit error = %v", err)
		}
		if info.Kind() != KindRevision || !info.Stamped() || info.Release() != "" || info.Commit() != sampleCommit || info.Dirty() {
			t.Fatalf("unexpected clean revision info: %+v", info)
		}
		if got := info.FormatLine("wind"); got != "wind "+sampleCommit {
			t.Fatalf("FormatLine() = %q", got)
		}
		wantLDFlags := "-X " + LinkerPackage + ".commit=" + sampleCommit + " -X " + LinkerPackage + ".dirty=false"
		if got := info.LDFlags(); got != wantLDFlags {
			t.Fatalf("LDFlags() = %q, want %q", got, wantLDFlags)
		}
	})

	t.Run("dirty revision build", func(t *testing.T) {
		t.Parallel()
		for _, flag := range []string{"true", "1"} {
			info, err := ParseExplicit(Explicit{Commit: sampleCommit, Dirty: flag})
			if err != nil {
				t.Fatalf("dirty=%q error = %v", flag, err)
			}
			if info.Kind() != KindRevision || !info.Stamped() || !info.Dirty() {
				t.Fatalf("dirty=%q unexpected info: %+v", flag, info)
			}
			if got := info.FormatLine("wind"); got != "wind "+sampleCommit+"-dirty" {
				t.Fatalf("dirty=%q FormatLine() = %q", flag, got)
			}
			wantLDFlags := "-X " + LinkerPackage + ".commit=" + sampleCommit + " -X " + LinkerPackage + ".dirty=true"
			if got := info.LDFlags(); got != wantLDFlags {
				t.Fatalf("dirty=%q LDFlags() = %q, want %q", flag, got, wantLDFlags)
			}
		}
	})

	t.Run("empty explicit returns unstamped without error", func(t *testing.T) {
		t.Parallel()
		info, err := ParseExplicit(Explicit{Release: "  ", Commit: "\t", Dirty: "\n"})
		if err != nil {
			t.Fatalf("ParseExplicit error = %v", err)
		}
		if info.Kind() != KindUnstamped || info.Stamped() || info.String() != UnstampedLabel {
			t.Fatalf("unexpected unstamped info: %+v", info)
		}
		if got := info.LDFlags(); got != "" {
			t.Fatalf("unstamped LDFlags() = %q, want empty", got)
		}
		if got := info.FormatLine(""); got != UnstampedLabel {
			t.Fatalf("FormatLine(\"\") = %q", got)
		}
		if got := info.FormatLine("wind"); got != "wind unstamped" {
			t.Fatalf("FormatLine(\"wind\") = %q", got)
		}
	})

	t.Run("rejects invalid combinations", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			explicit Explicit
			wantErr  error
		}{
			{name: "release without commit", explicit: Explicit{Release: "v0.1.8"}, wantErr: ErrInvalidCommit},
			{name: "dirty without commit", explicit: Explicit{Dirty: "true"}, wantErr: ErrInvalidCommit},
			{name: "malformed commit", explicit: Explicit{Commit: "deadbeef"}, wantErr: ErrInvalidCommit},
			{name: "prerelease tag", explicit: Explicit{Release: "v0.1.8-rc.1", Commit: sampleCommit}, wantErr: ErrInvalidRelease},
			{name: "dirty release true", explicit: Explicit{Release: "v0.1.8", Commit: sampleCommit, Dirty: "true"}, wantErr: ErrDirtyRelease},
			{name: "dirty release 1", explicit: Explicit{Release: "v0.1.8", Commit: sampleCommit, Dirty: "1"}, wantErr: ErrDirtyRelease},
			{name: "invalid dirty flag", explicit: Explicit{Commit: sampleCommit, Dirty: "maybe"}, wantErr: ErrInvalidDirty},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if _, err := ParseExplicit(tc.explicit); !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParseExplicit(%+v) err = %v, want %v", tc.explicit, err, tc.wantErr)
				}
			})
		}
	})
}

func TestResolvePrecedenceAndVCSFallback(t *testing.T) {
	t.Parallel()

	const vcsCommit = "fedcba9876543210fedcba9876543210fedcba98"
	cleanVCS := &debug.BuildInfo{
		Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: vcsCommit},
			{Key: "vcs.modified", Value: "false"},
		},
	}
	dirtyVCS := &debug.BuildInfo{
		Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: vcsCommit},
			{Key: "vcs.modified", Value: "true"},
		},
	}

	t.Run("explicit stamp overrides VCS metadata", func(t *testing.T) {
		t.Parallel()
		got := Resolve(Explicit{Release: "v0.1.8", Commit: sampleCommit, Dirty: "false"}, dirtyVCS)
		if got.FormatLine("wind") != "wind v0.1.8 ("+sampleCommit+")" {
			t.Fatalf("got %q", got.FormatLine("wind"))
		}
	})

	t.Run("malformed explicit stamp never falls back to ambient VCS", func(t *testing.T) {
		t.Parallel()
		for _, malformed := range []Explicit{
			{Release: "v0.1.8-rc.1", Commit: sampleCommit},
			{Release: "v0.1.8", Commit: sampleCommit, Dirty: "true"},
			{Commit: "not-a-sha"},
			{Commit: sampleCommit, Dirty: "maybe"},
		} {
			got := Resolve(malformed, cleanVCS)
			if got.Kind() != KindUnstamped {
				t.Fatalf("Resolve(%+v) = %q, want unstamped", malformed, got)
			}
		}
	})

	t.Run("falls back to Go embedded git VCS metadata", func(t *testing.T) {
		t.Parallel()
		if got := Resolve(Explicit{}, cleanVCS); got.FormatLine("wind") != "wind "+vcsCommit {
			t.Fatalf("clean VCS = %q", got.FormatLine("wind"))
		}
		if got := Resolve(Explicit{}, dirtyVCS); got.FormatLine("wind") != "wind "+vcsCommit+"-dirty" {
			t.Fatalf("dirty VCS = %q", got.FormatLine("wind"))
		}
		omittedModified := &debug.BuildInfo{
			Settings: []debug.BuildSetting{
				{Key: "vcs", Value: "git"},
				{Key: "vcs.revision", Value: vcsCommit},
			},
		}
		if got := Resolve(Explicit{}, omittedModified); got.FormatLine("wind") != "wind "+vcsCommit {
			t.Fatalf("omitted modified = %q", got.FormatLine("wind"))
		}
	})

	t.Run("rejects absent or non-git or malformed VCS metadata", func(t *testing.T) {
		t.Parallel()
		cases := []*debug.BuildInfo{
			nil,
			{},
			{Settings: []debug.BuildSetting{{Key: "vcs", Value: "hg"}, {Key: "vcs.revision", Value: vcsCommit}}},
			{Settings: []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: "short"}}},
			{Settings: []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: vcsCommit}, {Key: "vcs.modified", Value: "bogus"}}},
		}
		for _, bi := range cases {
			if got := Resolve(Explicit{}, bi); got.Kind() != KindUnstamped {
				t.Fatalf("Resolve(bi=%+v) = %q, want unstamped", bi, got)
			}
		}
	})

	t.Run("Current is always valid or unstamped", func(t *testing.T) {
		t.Parallel()
		info := Current()
		if info.Stamped() && !IsValidCommit(info.Commit()) {
			t.Fatalf("Current() returned stamped info with invalid commit: %+v", info)
		}
	})
}
