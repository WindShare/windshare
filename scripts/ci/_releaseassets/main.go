// releaseassets packages verified release binaries from an already verified source bundle.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	kindAll   = "all"
	kindCLI   = "cli"
	kindRelay = "relay"

	windBuildInfoPackage = "github.com/windshare/windshare/internal/buildinfo"
	windProbeTimeout     = 5 * time.Second
	commitHexLength      = 40
	maxReleaseLength     = 64
)

type releaseTarget struct {
	goos   string
	goarch string
}

var defaultCLITargets = []releaseTarget{
	{goos: "darwin", goarch: "arm64"},
	{goos: "darwin", goarch: "amd64"},
	{goos: "linux", goarch: "amd64"},
	{goos: "linux", goarch: "arm64"},
	{goos: "windows", goarch: "amd64"},
	{goos: "windows", goarch: "arm64"},
}

var supportedCLITargets = map[releaseTarget]struct{}{
	{goos: "darwin", goarch: "arm64"}:  {},
	{goos: "darwin", goarch: "amd64"}:  {},
	{goos: "linux", goarch: "amd64"}:   {},
	{goos: "linux", goarch: "arm64"}:   {},
	{goos: "windows", goarch: "amd64"}: {},
	{goos: "windows", goarch: "arm64"}: {},
}

var cliBundleDocs = []string{
	"LICENSE",
	"NOTICE",
	"docs/installation.md",
	"third_party/pion/README.md",
	"third_party/pion/manifest.json",
	"third_party/pion/sctp/LICENSE",
}

var relayBundleDocs = []string{
	"LICENSE",
	"NOTICE",
	"docs/stun.md",
	"scripts/deploy/wsrelay/README.md",
	"relay-rust/crates/relay-native/README.md",
}

func main() {
	source := flag.String("source", "", "extracted verified source root")
	archive := flag.String("source-zip", "", "verified source bundle")
	out := flag.String("out", "", "new assets directory")
	version := flag.String("version", "", "release version")
	commit := flag.String("commit", "", "release commit")
	kind := flag.String("kind", kindAll, "package artifact kind: all, cli, or relay")
	targets := flag.String("targets", "", "comma-separated CLI os/arch targets (defaults to full CLI matrix)")
	flag.Parse()

	if err := runPackage(*source, *archive, *out, *version, *commit, *kind, *targets); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runPackage(source, archive, out, version, commit, kind, rawTargets string) error {
	if kind == kindRelay && strings.TrimSpace(rawTargets) != "" {
		return errors.New("-targets is only valid when -kind includes cli")
	}
	parsedTargets, err := parseCLITargets(rawTargets)
	if err != nil {
		return err
	}
	return buildAssets(source, archive, out, version, commit, kind, parsedTargets)
}

func parseCLITargets(raw string) ([]releaseTarget, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return slices.Clone(defaultCLITargets), nil
	}
	parts := strings.Split(trimmed, ",")
	seen := make(map[releaseTarget]struct{}, len(parts))
	result := make([]releaseTarget, 0, len(parts))
	for _, entry := range parts {
		spec := strings.TrimSpace(entry)
		goos, goarch, ok := strings.Cut(spec, "/")
		if !ok || goos == "" || goarch == "" {
			return nil, fmt.Errorf("invalid CLI target %q (expected os/arch)", spec)
		}
		target := releaseTarget{goos: goos, goarch: goarch}
		if _, supported := supportedCLITargets[target]; !supported {
			return nil, fmt.Errorf("unsupported CLI release target %s/%s", goos, goarch)
		}
		if _, duplicate := seen[target]; duplicate {
			return nil, fmt.Errorf("duplicate CLI release target %s/%s", goos, goarch)
		}
		seen[target] = struct{}{}
		result = append(result, target)
	}
	return result, nil
}

func archiveName(product, version string, target releaseTarget) string {
	extension := ".tar.gz"
	if target.goos == "windows" {
		extension = ".zip"
	}
	return fmt.Sprintf("%s-%s-%s-%s%s", product, version, target.goos, target.goarch, extension)
}

func buildAssets(source, archive, out, version, commit, kind string, cliTargets []releaseTarget) error {
	if source == "" || archive == "" || out == "" {
		return errors.New("source, source-zip, and out are required")
	}
	if !isCanonicalReleaseVersion(version) {
		return fmt.Errorf("invalid release version %q: must have the form vX.Y.Z without leading zeroes", version)
	}
	if !isLowerHexCommit(commit) {
		return fmt.Errorf("invalid release commit %q: must be a 40-character lowercase hex SHA", commit)
	}
	if kind != kindAll && kind != kindCLI && kind != kindRelay {
		return fmt.Errorf("unsupported package kind %q (expected all, cli, or relay)", kind)
	}
	if (kind == kindAll || kind == kindCLI) && len(cliTargets) == 0 {
		return errors.New("at least one CLI target is required")
	}
	if err := os.Mkdir(out, 0o755); err != nil {
		return err
	}

	produced := make([]string, 0, len(cliTargets)+2)
	if kind == kindAll || kind == kindCLI {
		for _, target := range cliTargets {
			name, err := buildCLIArchive(source, out, version, commit, target)
			if err != nil {
				return err
			}
			produced = append(produced, name)
		}
	}
	if kind == kindAll || kind == kindRelay {
		name, err := buildRelayArchive(source, out, version, commit)
		if err != nil {
			return err
		}
		produced = append(produced, name)
	}

	sourceName := "windshare-" + version + "-source.zip"
	if err := copyFile(archive, filepath.Join(out, sourceName)); err != nil {
		return err
	}
	produced = append(produced, sourceName)
	slices.Sort(produced)

	return writeChecksums(out, checksumFilename(kind), produced)
}

func checksumFilename(kind string) string {
	switch kind {
	case kindCLI:
		return "SHA256SUMS-cli"
	case kindRelay:
		return "SHA256SUMS-relay-" + runtime.GOOS + "-" + runtime.GOARCH
	default:
		return "SHA256SUMS-all-" + runtime.GOOS + "-" + runtime.GOARCH
	}
}

func buildCLIArchive(source, out, version, commit string, target releaseTarget) (string, error) {
	staging, err := os.MkdirTemp("", "windshare-cli-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	extension := executableExtension(target.goos)
	binaryRel := "wind" + extension
	binaryPath := filepath.Join(staging, binaryRel)
	if err := buildWind(source, binaryPath, version, commit, target); err != nil {
		return "", err
	}

	executables := map[string]struct{}{binaryRel: {}}
	if err := stageBundleFiles(source, staging, cliBundleDocs, version, commit); err != nil {
		return "", err
	}
	installFiles := []string{"scripts/install/install.sh"}
	if target.goos == "windows" {
		installFiles = []string{"scripts/install/windows/install.ps1", "scripts/install/windows/network.psm1"}
	} else {
		executables["scripts/install/install.sh"] = struct{}{}
	}
	for _, path := range installFiles {
		if err := copyFile(filepath.Join(source, filepath.FromSlash(path)), filepath.Join(staging, filepath.FromSlash(path))); err != nil {
			return "", err
		}
	}

	name := archiveName("windshare", version, target)
	if err := writeArchive(filepath.Join(out, name), staging, "windshare-"+version+"/", target.goos, executables); err != nil {
		return "", err
	}
	return name, nil
}

func buildWind(source, destination, version, commit string, target releaseTarget) error {
	ldflags, err := windBuildLDFlags(version, commit)
	if err != nil {
		return err
	}
	command := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", destination, "./cmd/wind")
	command.Dir = source
	command.Env = buildEnvironment(target.goos, target.goarch)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("build wind (%s/%s): %s: %w", target.goos, target.goarch, output, err)
	}
	if target.goos == runtime.GOOS && target.goarch == runtime.GOARCH {
		return probeWindVersion(destination, version, commit)
	}
	return nil
}

func windBuildLDFlags(version, commit string) (string, error) {
	if !isCanonicalReleaseVersion(version) {
		return "", fmt.Errorf("invalid release version %q: must have the form vX.Y.Z without leading zeroes", version)
	}
	if !isLowerHexCommit(commit) {
		return "", fmt.Errorf("invalid release commit %q: must be a 40-character lowercase hex SHA", commit)
	}
	return fmt.Sprintf(
		"-X %s.release=%s -X %s.commit=%s -X %s.dirty=false",
		windBuildInfoPackage, version,
		windBuildInfoPackage, commit,
		windBuildInfoPackage,
	), nil
}

func expectedWindVersion(version, commit string) string {
	return fmt.Sprintf("wind %s (%s)", version, commit)
}

func probeWindVersion(executable, version, commit string) error {
	// Probe the host-runnable release binary so an unstamped build or drifted
	// linker symbol fails packaging immediately instead of shipping to users.
	ctx, cancel := context.WithTimeout(context.Background(), windProbeTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, executable, "--version")
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("probe release wind version: stdout=%q stderr=%q: %w", stdout.String(), stderr.String(), err)
	}
	if stderr.Len() != 0 {
		return fmt.Errorf("release wind --version wrote unexpected stderr %q", stderr.String())
	}
	expected := expectedWindVersion(version, commit)
	if actual := strings.TrimSpace(stdout.String()); actual != expected {
		return fmt.Errorf("release wind version = %q, want %q", actual, expected)
	}
	return nil
}

// Release version and commit validators intentionally stay stdlib-only instead
// of importing internal/buildinfo so WINDSHARE_RELEASE_VERIFIER_PATHS remains a
// minimal self-contained verifier closure.
func isLowerHexCommit(value string) bool {
	if len(value) != commitHexLength {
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

func isCanonicalReleaseVersion(value string) bool {
	if len(value) > maxReleaseLength {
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

func buildRelayArchive(source, out, version, commit string) (string, error) {
	staging, err := os.MkdirTemp("", "windshare-relay-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	target := releaseTarget{goos: runtime.GOOS, goarch: runtime.GOARCH}
	binaryRel := "wsrelay" + executableExtension(target.goos)
	if err := buildNativeRelay(source, filepath.Join(staging, binaryRel), version, commit); err != nil {
		return "", err
	}
	if err := stageBundleFiles(source, staging, relayBundleDocs, version, commit); err != nil {
		return "", err
	}

	name := archiveName("wsrelay", version, target)
	executables := map[string]struct{}{binaryRel: {}}
	if err := writeArchive(filepath.Join(out, name), staging, "wsrelay-"+version+"/", target.goos, executables); err != nil {
		return "", err
	}
	return name, nil
}

func stageBundleFiles(source, staging string, paths []string, version, commit string) error {
	for _, path := range paths {
		if err := copyFile(filepath.Join(source, filepath.FromSlash(path)), filepath.Join(staging, filepath.FromSlash(path))); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(staging, "VERSION"), []byte(version+"\n"+commit+"\n"), 0o644)
}

func writeArchive(destination, staging, prefix, goos string, executables map[string]struct{}) error {
	if goos == "windows" {
		return archiveZip(destination, staging, prefix, executables)
	}
	return archiveTarGz(destination, staging, prefix, executables)
}

func writeChecksums(out, filename string, files []string) error {
	var sums strings.Builder
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			return err
		}
		digest := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(digest[:]), name)
	}
	return os.WriteFile(filepath.Join(out, filename), []byte(sums.String()), 0o644)
}

func executableExtension(goos string) string {
	if goos == "windows" {
		return ".exe"
	}
	return ""
}

func buildEnvironment(goos, goarch string) []string {
	var environment []string
	goflags := ""
	for _, item := range os.Environ() {
		key, value, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "GOWORK", "GOENV", "CGO_ENABLED", "GOOS", "GOARCH", "GOAMD64", "GOARM64", "GOEXPERIMENT", "GOFIPS140":
			continue
		case "GOFLAGS":
			// Release scripts pass -modcacherw so disposable module caches stay removable
			// on exit cleanup; strip every other ambient flag to keep builds deterministic.
			for _, flag := range strings.Fields(value) {
				if flag == "-modcacherw" {
					goflags = "-modcacherw"
					break
				}
			}
			continue
		}
		environment = append(environment, item)
	}
	return append(environment, "GOWORK=off", "GOENV=off", "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOFLAGS="+goflags)
}
