// Command windstamp inspects a local Git source checkout and prints the
// canonical `go build -ldflags` argument for internal/buildinfo. Non-Git
// directories, nested source bundles, and unavailable Git toolchains emit an
// empty string and exit 0 so optional stamping never breaks source installs.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/windshare/windshare/internal/buildinfo"
)

const gitCommandTimeout = 10 * time.Second

type gitCommandFunc func(ctx context.Context, root string, args ...string) (string, error)

func main() {
	root := flag.String("root", ".", "source checkout root")
	flag.Parse()
	if ldflags := resolveBuildInfo(context.Background(), *root, runIsolatedGit).LDFlags(); ldflags != "" {
		_, _ = fmt.Fprintln(os.Stdout, ldflags)
	}
}

func resolveBuildInfo(ctx context.Context, root string, runGit gitCommandFunc) buildinfo.Info {
	if runGit == nil {
		return buildinfo.Info{}
	}
	rootStat, err := os.Stat(root)
	if err != nil || !rootStat.IsDir() {
		return buildinfo.Info{}
	}
	// Require root itself to be the Git toplevel (compared by filesystem
	// identity so symlinks, Windows junctions, and 8.3 aliases match while
	// extracted source bundles nested inside an outer repo stay unstamped).
	rawTop, err := runGit(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return buildinfo.Info{}
	}
	topPath := filepath.FromSlash(strings.TrimSpace(rawTop))
	if topPath == "" {
		return buildinfo.Info{}
	}
	topStat, err := os.Stat(topPath)
	if err != nil || !os.SameFile(rootStat, topStat) {
		return buildinfo.Info{}
	}

	rawCommit, err := runGit(ctx, root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return buildinfo.Info{}
	}
	commit := strings.TrimSpace(rawCommit)
	if !buildinfo.IsValidCommit(commit) {
		return buildinfo.Info{}
	}

	statusOut, err := runGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return buildinfo.Info{}
	}
	isDirty := strings.TrimSpace(statusOut) != ""
	releaseTag := ""
	if !isDirty {
		if tagsOut, tagErr := runGit(ctx, root, "tag", "--points-at", "HEAD"); tagErr == nil {
			releaseTag = uniqueCanonicalReleaseTag(tagsOut)
		}
	}

	info, err := buildinfo.FromParts(releaseTag, commit, isDirty)
	if err != nil {
		return buildinfo.Info{}
	}
	return info
}

func uniqueCanonicalReleaseTag(rawTags string) string {
	var matched string
	for line := range strings.SplitSeq(rawTags, "\n") {
		tag := strings.TrimSpace(line)
		if tag == "" || !buildinfo.IsValidRelease(tag) {
			continue
		}
		if matched != "" {
			return ""
		}
		matched = tag
	}
	return matched
}

func isolatedGitEnvironment(inherited []string) []string {
	env := make([]string, 0, len(inherited)+2)
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
}

func runIsolatedGit(ctx context.Context, root string, args ...string) (string, error) {
	return runIsolatedGitWithEnv(ctx, root, os.Environ(), args...)
}

func runIsolatedGitWithEnv(ctx context.Context, root string, inherited []string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, gitCommandTimeout)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-C", root)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(cmdCtx, "git", fullArgs...)
	cmd.Env = isolatedGitEnvironment(inherited)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}
