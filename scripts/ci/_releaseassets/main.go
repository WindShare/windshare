// releaseassets packages verified release binaries and renders distribution metadata.
package main

import (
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
	"strings"
)

const (
	modePackage  = "package"
	modeHomebrew = "homebrew"

	kindAll   = "all"
	kindCLI   = "cli"
	kindRelay = "relay"

	defaultHomebrewRepo = "WindShare/windshare"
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
	mode := flag.String("mode", modePackage, "operation mode: package or homebrew")
	source := flag.String("source", "", "extracted verified source root")
	archive := flag.String("source-zip", "", "verified source bundle")
	out := flag.String("out", "", "output directory (package) or formula path (homebrew)")
	version := flag.String("version", "", "release version")
	commit := flag.String("commit", "", "release commit")
	kind := flag.String("kind", kindAll, "package artifact kind: all, cli, or relay")
	targets := flag.String("targets", "", "comma-separated CLI os/arch targets (defaults to full CLI matrix)")
	checksums := flag.String("checksums", "", "SHA256SUMS file path for homebrew rendering")
	repo := flag.String("repo", defaultHomebrewRepo, "GitHub repository owner/name for homebrew formula")
	flag.Parse()

	var err error
	switch *mode {
	case modePackage:
		if *kind == kindRelay && strings.TrimSpace(*targets) != "" {
			err = errors.New("-targets is only valid when -kind includes cli")
			break
		}
		var parsedTargets []releaseTarget
		parsedTargets, err = parseCLITargets(*targets)
		if err == nil {
			err = buildAssets(*source, *archive, *out, *version, *commit, *kind, parsedTargets)
		}
	case modeHomebrew:
		err = writeHomebrewFormula(*version, *repo, *checksums, *out)
	default:
		err = fmt.Errorf("unsupported mode %q (expected %q or %q)", *mode, modePackage, modeHomebrew)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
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
	if source == "" || archive == "" || out == "" || !safeIdentity(version) || !safeIdentity(commit) {
		return errors.New("source, source-zip, out, version and commit are required")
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
		return "SHA256SUMS-" + runtime.GOOS + "-" + runtime.GOARCH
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
	command := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", filepath.Join(staging, binaryRel), "./cmd/wind")
	command.Dir = source
	command.Env = buildEnvironment(target.goos, target.goarch)
	if output, err := command.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build wind (%s/%s): %s: %w", target.goos, target.goarch, output, err)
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

func buildRelayArchive(source, out, version, commit string) (string, error) {
	staging, err := os.MkdirTemp("", "windshare-relay-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	target := releaseTarget{goos: runtime.GOOS, goarch: runtime.GOARCH}
	binaryRel := "wsrelay" + executableExtension(target.goos)
	if err := buildNativeRelay(source, filepath.Join(staging, binaryRel)); err != nil {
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

func safeIdentity(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		isLower := character >= 'a' && character <= 'z'
		isDigit := character >= '0' && character <= '9'
		if !isLower && !isDigit && character != '.' && character != '-' {
			return false
		}
	}
	return true
}

func buildEnvironment(goos, goarch string) []string {
	var environment []string
	goflags := ""
	for _, item := range os.Environ() {
		key, value, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "GOWORK", "CGO_ENABLED", "GOOS", "GOARCH":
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
	return append(environment, "GOWORK=off", "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOFLAGS="+goflags)
}
