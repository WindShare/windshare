// homebrewformula renders Formula/wind.rb from a published release's SHA256SUMS manifest.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/windshare/windshare/scripts/ci/_releaseassets/assetname"
)

const defaultHomebrewRepo = "WindShare/windshare"

var (
	// Match release-ref.sh and relay-native/build.rs: canonical vX.Y.Z without leading zeroes.
	releaseVersionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	githubRepoPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	sha256HexPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func main() {
	version := flag.String("version", "", "release version (vX.Y.Z)")
	repo := flag.String("repo", defaultHomebrewRepo, "GitHub repository owner/name")
	checksums := flag.String("checksums", "", "unified SHA256SUMS manifest path")
	out := flag.String("out", "", "output formula file path (writes to stdout if omitted)")
	flag.Parse()

	if err := writeHomebrewFormula(*version, *repo, *checksums, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func writeHomebrewFormula(version, repo, checksumsPath, outPath string) error {
	if checksumsPath == "" {
		return errors.New("-checksums is required")
	}
	data, err := os.ReadFile(checksumsPath)
	if err != nil {
		return fmt.Errorf("read checksums: %w", err)
	}
	sums, err := parseSHA256Sums(data)
	if err != nil {
		return err
	}
	formula, err := renderHomebrewFormula(version, repo, sums)
	if err != nil {
		return err
	}
	if outPath == "" {
		_, err = os.Stdout.WriteString(formula)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(formula), 0o644)
}

func parseSHA256Sums(content []byte) (map[string]string, error) {
	sums := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(content))
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("checksums line %d: expected '<sha256>  <filename>'", lineNumber)
		}
		// GNU sha256sum can mark binary input with '*' on platforms with text mode.
		digest, name := fields[0], strings.TrimPrefix(fields[1], "*")
		if name == "" {
			return nil, fmt.Errorf("line %d: missing archive name", lineNumber)
		}
		if !sha256HexPattern.MatchString(digest) {
			return nil, fmt.Errorf("checksums line %d: invalid SHA-256 digest %q", lineNumber, digest)
		}
		if _, duplicate := sums[name]; duplicate {
			return nil, fmt.Errorf("checksums line %d: duplicate entry for %q", lineNumber, name)
		}
		sums[name] = digest
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan checksums: %w", err)
	}
	return sums, nil
}

func renderHomebrewFormula(version, repo string, sums map[string]string) (string, error) {
	if !releaseVersionPattern.MatchString(version) {
		return "", fmt.Errorf("invalid release version %q (expected vX.Y.Z without leading zeroes)", version)
	}
	if !githubRepoPattern.MatchString(repo) {
		return "", fmt.Errorf("invalid GitHub repository %q (expected owner/name)", repo)
	}

	darwinARM64 := assetname.CLI(version, "darwin", "arm64")
	darwinAMD64 := assetname.CLI(version, "darwin", "amd64")
	linuxARM64 := assetname.CLI(version, "linux", "arm64")
	linuxAMD64 := assetname.CLI(version, "linux", "amd64")

	for _, name := range []string{darwinARM64, darwinAMD64, linuxARM64, linuxAMD64} {
		digest, ok := sums[name]
		if !ok || !sha256HexPattern.MatchString(digest) {
			return "", fmt.Errorf("missing valid SHA-256 for %s", name)
		}
	}

	baseURL := fmt.Sprintf("https://github.com/%s/releases/download/%s", repo, version)
	bareVersion := strings.TrimPrefix(version, "v")

	var out strings.Builder
	fmt.Fprintf(&out, "class Wind < Formula\n")
	fmt.Fprintf(&out, "  desc \"End-to-end encrypted instant file and folder sharing CLI\"\n")
	fmt.Fprintf(&out, "  homepage \"https://github.com/%s\"\n", repo)
	fmt.Fprintf(&out, "  version \"%s\"\n", bareVersion)
	fmt.Fprintf(&out, "  license \"AGPL-3.0-or-later\"\n\n")

	fmt.Fprintf(&out, "  on_macos do\n")
	fmt.Fprintf(&out, "    if Hardware::CPU.arm?\n")
	fmt.Fprintf(&out, "      url \"%s/%s\"\n", baseURL, darwinARM64)
	fmt.Fprintf(&out, "      sha256 \"%s\"\n", sums[darwinARM64])
	fmt.Fprintf(&out, "    else\n")
	fmt.Fprintf(&out, "      url \"%s/%s\"\n", baseURL, darwinAMD64)
	fmt.Fprintf(&out, "      sha256 \"%s\"\n", sums[darwinAMD64])
	fmt.Fprintf(&out, "    end\n")
	fmt.Fprintf(&out, "  end\n\n")

	fmt.Fprintf(&out, "  on_linux do\n")
	fmt.Fprintf(&out, "    if Hardware::CPU.arm? && Hardware::CPU.is_64_bit?\n")
	fmt.Fprintf(&out, "      url \"%s/%s\"\n", baseURL, linuxARM64)
	fmt.Fprintf(&out, "      sha256 \"%s\"\n", sums[linuxARM64])
	fmt.Fprintf(&out, "    elsif Hardware::CPU.intel? && Hardware::CPU.is_64_bit?\n")
	fmt.Fprintf(&out, "      url \"%s/%s\"\n", baseURL, linuxAMD64)
	fmt.Fprintf(&out, "      sha256 \"%s\"\n", sums[linuxAMD64])
	fmt.Fprintf(&out, "    end\n")
	fmt.Fprintf(&out, "  end\n\n")

	fmt.Fprintf(&out, "  def install\n")
	fmt.Fprintf(&out, "    bin.install \"wind\"\n")
	fmt.Fprintf(&out, "  end\n\n")

	// wind writes its version to stdout and its usage summary to stderr, exiting 0.
	fmt.Fprintf(&out, "  test do\n")
	fmt.Fprintf(&out, "    assert_match \"wind v#{version} (\", shell_output(\"#{bin}/wind --version\")\n")
	fmt.Fprintf(&out, "    assert_match \"Usage:\", shell_output(\"#{bin}/wind --help 2>&1\")\n")
	fmt.Fprintf(&out, "  end\n")
	fmt.Fprintf(&out, "end\n")
	return out.String(), nil
}
