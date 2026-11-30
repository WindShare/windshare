package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/windshare/windshare/internal/buildinfo"
)

func TestIsolatedGitEnvironmentStripsGitNamespace(t *testing.T) {
	t.Parallel()
	env := isolatedGitEnvironment([]string{
		"PATH=/usr/bin",
		"GIT_DIR=/outside/.git",
		"git_work_tree=/outside",
		"Git_Config_Global=/outside/gitconfig",
		"HOME=/home/user",
	})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "/outside") {
		t.Fatalf("leaked ambient GIT_* entry: %v", env)
	}
	if !strings.Contains(joined, "PATH=/usr/bin") ||
		!strings.Contains(joined, "HOME=/home/user") ||
		!strings.Contains(joined, "GIT_TERMINAL_PROMPT=0") ||
		!strings.Contains(joined, "LC_ALL=C") {
		t.Fatalf("missing expected environment entries: %v", env)
	}
}

func TestUniqueCanonicalReleaseTag(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "single canonical", raw: "v0.1.8\n", want: "v0.1.8"},
		{name: "canonical with non-canonical siblings", raw: "v0.1.8-rc.1\r\nv01.2.3\nv0.1.8\nv18446744073709551616.0.0\n", want: "v0.1.8"},
		{name: "multiple canonical stays ambiguous", raw: "v0.1.8\nv0.1.9\n", want: ""},
		{name: "only invalid tags", raw: "v0.1.8-rc.1\nrelease-1\nv01.2.3\n", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := uniqueCanonicalReleaseTag(tc.raw); got != tc.want {
				t.Fatalf("uniqueCanonicalReleaseTag(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestResolveBuildInfoFailsSoftOnErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if got := resolveBuildInfo(context.Background(), dir, nil); got.Stamped() {
		t.Fatalf("nil runner returned stamped info: %v", got)
	}
	if got := resolveBuildInfo(context.Background(), filepath.Join(dir, "missing"), func(context.Context, string, ...string) (string, error) {
		return dir, nil
	}); got.Stamped() {
		t.Fatalf("missing root returned stamped info: %v", got)
	}
	failing := func(context.Context, string, ...string) (string, error) {
		return "", errors.New("git unavailable")
	}
	if got := resolveBuildInfo(context.Background(), dir, failing); got.Stamped() {
		t.Fatalf("failing runner returned stamped info: %v", got)
	}
}

func TestResolveBuildInfoAgainstRealGitRepositories(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable:", err)
	}

	cases := []struct {
		name        string
		tags        []string
		dirty       bool
		nestedInGit bool
		wantKind    buildinfo.Kind
		wantRelease string
		wantDirty   bool
	}{
		{
			name:        "clean canonical release tag",
			tags:        []string{"v0.1.8"},
			wantKind:    buildinfo.KindRelease,
			wantRelease: "v0.1.8",
		},
		{
			name:     "clean untagged commit",
			wantKind: buildinfo.KindRevision,
		},
		{
			name:      "dirty tagged checkout clears release",
			tags:      []string{"v0.1.8"},
			dirty:     true,
			wantKind:  buildinfo.KindRevision,
			wantDirty: true,
		},
		{
			name:     "prerelease and overflow tags are ignored",
			tags:     []string{"v0.1.8-rc.1", "v01.2.3", "v18446744073709551616.0.0"},
			wantKind: buildinfo.KindRevision,
		},
		{
			name:     "multiple canonical tags stay revision-only",
			tags:     []string{"v0.1.8", "v0.1.9"},
			wantKind: buildinfo.KindRevision,
		},
		{
			name:        "extracted source inside enclosing git repo stays unstamped",
			tags:        []string{"v0.1.8"},
			nestedInGit: true,
			wantKind:    buildinfo.KindUnstamped,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			gitRoot := filepath.Join(root, "repo with spaces")
			source := gitRoot
			if tc.nestedInGit {
				source = filepath.Join(gitRoot, "extracted source")
			}
			if err := os.MkdirAll(source, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gitRoot, "tracked.txt"), []byte("tracked\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runTestGit(t, gitRoot, "init", "--quiet")
			runTestGit(t, gitRoot, "add", "tracked.txt")
			runTestGit(t, gitRoot, "-c", "user.name=WindShare", "-c", "user.email=test@windshare.invalid", "commit", "--quiet", "-m", "fixture")
			headSHA := strings.TrimSpace(runTestGit(t, gitRoot, "rev-parse", "HEAD"))
			for _, tag := range tc.tags {
				runTestGit(t, gitRoot, "tag", tag)
			}
			if tc.dirty {
				if err := os.WriteFile(filepath.Join(source, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// Ambient GIT_* redirects must neither hijack a real repo nor cause
			// an extracted source tree to inherit an enclosing repository.
			inherited := os.Environ()
			if tc.nestedInGit {
				inherited = append(inherited,
					"GIT_DIR="+filepath.Join(gitRoot, ".git"),
					"GIT_WORK_TREE="+gitRoot,
				)
			} else {
				inherited = append(inherited,
					"GIT_DIR="+filepath.Join(root, "redirected.git"),
					"GIT_WORK_TREE="+filepath.Join(root, "redirected-worktree"),
				)
			}

			got := resolveBuildInfo(context.Background(), source, func(ctx context.Context, root string, args ...string) (string, error) {
				return runIsolatedGitWithEnv(ctx, root, inherited, args...)
			})
			if got.Kind() != tc.wantKind || got.Release() != tc.wantRelease || got.Dirty() != tc.wantDirty {
				t.Fatalf("got %+v (kind=%v release=%q dirty=%v), want kind=%v release=%q dirty=%v",
					got, got.Kind(), got.Release(), got.Dirty(), tc.wantKind, tc.wantRelease, tc.wantDirty)
			}
			wantCommit := ""
			if tc.wantKind != buildinfo.KindUnstamped {
				wantCommit = headSHA
			}
			if got.Commit() != wantCommit {
				t.Fatalf("commit = %q, want %q", got.Commit(), wantCommit)
			}
		})
	}
}

func TestResolveBuildInfoThroughAliasedDirectory(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable:", err)
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real repo")
	aliasDir := filepath.Join(base, "alias repo")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "tracked.txt"), []byte("tracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, realDir, "init", "--quiet")
	runTestGit(t, realDir, "add", "tracked.txt")
	runTestGit(t, realDir, "-c", "user.name=WindShare", "-c", "user.email=test@windshare.invalid", "commit", "--quiet", "-m", "fixture")
	runTestGit(t, realDir, "tag", "v0.2.0")
	headSHA := strings.TrimSpace(runTestGit(t, realDir, "rev-parse", "HEAD"))

	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", aliasDir, realDir).CombinedOutput(); err != nil {
			t.Fatalf("create directory junction: %v\n%s", err, out)
		}
		t.Cleanup(func() { _ = os.Remove(aliasDir) })
	} else {
		if err := os.Symlink(realDir, aliasDir); err != nil {
			t.Fatalf("create directory symlink: %v", err)
		}
	}

	got := resolveBuildInfo(context.Background(), aliasDir, runIsolatedGit)
	if got.Kind() != buildinfo.KindRelease || got.Release() != "v0.2.0" || got.Commit() != headSHA {
		t.Fatalf("aliased directory resolved to %+v, want release v0.2.0 (%s)", got, headSHA)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = isolatedGitEnvironment(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
