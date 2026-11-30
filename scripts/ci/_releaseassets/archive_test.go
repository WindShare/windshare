package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackagedZipAndTarGzPermissions(t *testing.T) {
	directory := t.TempDir()
	for _, rel := range []string{"wind", "scripts/install/install.sh", "LICENSE"} {
		full := filepath.Join(directory, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(rel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	executables := map[string]struct{}{
		"wind":                       {},
		"scripts/install/install.sh": {},
	}

	zipPath := filepath.Join(t.TempDir(), "release.zip")
	if err := archiveZip(zipPath, directory, "windshare-v0.1.0/", executables); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(reader.File) != 3 {
		t.Fatalf("zip entry count = %d, want 3", len(reader.File))
	}
	for _, file := range reader.File {
		wantPerm := os.FileMode(0o755)
		if strings.HasSuffix(file.Name, "/LICENSE") {
			wantPerm = 0o644
		}
		if file.Mode().Perm() != wantPerm {
			t.Fatalf("zip %s mode = %o, want %o", file.Name, file.Mode().Perm(), wantPerm)
		}
	}
	if err := archiveZip(zipPath, directory, "prefix/", executables); err == nil {
		t.Fatal("overwrote existing zip archive")
	}

	tarPath := filepath.Join(t.TempDir(), "release.tar.gz")
	if err := archiveTarGz(tarPath, directory, "windshare-v0.1.0/", executables); err != nil {
		t.Fatal(err)
	}
	tarEntries := readTarGzEntries(t, tarPath)
	if len(tarEntries) != 3 {
		t.Fatalf("tar.gz entry count = %d, want 3", len(tarEntries))
	}
	for name, mode := range tarEntries {
		wantMode := int64(0o755)
		if strings.HasSuffix(name, "/LICENSE") {
			wantMode = 0o644
		}
		if mode != wantMode {
			t.Fatalf("tar.gz %s mode = %o, want %o", name, mode, wantMode)
		}
	}
	if err := archiveTarGz(tarPath, directory, "prefix/", executables); err == nil {
		t.Fatal("overwrote existing tar.gz archive")
	}
}

func readTarGzEntries(t *testing.T, path string) map[string]int64 {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	entries := make(map[string]int64)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = header.Mode
	}
}

func TestParseCLITargetsAndArchiveNames(t *testing.T) {
	defaults, err := parseCLITargets("")
	if err != nil {
		t.Fatal(err)
	}
	if len(defaults) != len(defaultCLITargets) {
		t.Fatalf("default target count = %d, want %d", len(defaults), len(defaultCLITargets))
	}

	subset, err := parseCLITargets("darwin/arm64, windows/amd64")
	if err != nil {
		t.Fatal(err)
	}
	if len(subset) != 2 || subset[0] != (releaseTarget{"darwin", "arm64"}) || subset[1] != (releaseTarget{"windows", "amd64"}) {
		t.Fatalf("unexpected parsed targets: %+v", subset)
	}

	if got := archiveName("windshare", "v0.1.8", releaseTarget{"darwin", "arm64"}); got != "windshare-v0.1.8-darwin-arm64.tar.gz" {
		t.Fatalf("darwin archive name = %q", got)
	}
	if got := archiveName("windshare", "v0.1.8", releaseTarget{"windows", "amd64"}); got != "windshare-v0.1.8-windows-amd64.zip" {
		t.Fatalf("windows archive name = %q", got)
	}
	if got := archiveName("wsrelay", "v0.1.8", releaseTarget{"linux", "amd64"}); got != "wsrelay-v0.1.8-linux-amd64.tar.gz" {
		t.Fatalf("relay archive name = %q", got)
	}
	if got := checksumFilename(kindCLI); got != "SHA256SUMS-cli" {
		t.Fatalf("cli checksum filename = %q", got)
	}
	if got := checksumFilename(kindRelay); !strings.HasPrefix(got, "SHA256SUMS-relay-") {
		t.Fatalf("relay checksum filename = %q", got)
	}
	if got := checksumFilename(kindAll); !strings.HasPrefix(got, "SHA256SUMS-all-") {
		t.Fatalf("all checksum filename = %q", got)
	}

	for _, bad := range []string{"darwin", "darwin/", "/arm64", "plan9/amd64", "darwin/arm64,darwin/arm64"} {
		if _, err := parseCLITargets(bad); err == nil {
			t.Fatalf("accepted invalid CLI target list %q", bad)
		}
	}
}

func TestAssetInputAndBuildEnvironment(t *testing.T) {
	for _, value := range []string{"", "../v0.1.0", "v0/1", "v1;bad"} {
		if safeIdentity(value) {
			t.Fatal(value)
		}
	}
	if !safeIdentity("v0.1.0") {
		t.Fatal("version rejected")
	}
	t.Setenv("GOFLAGS", "-overlay=outside.json")
	t.Setenv("GOOS", "alien")
	t.Setenv("GOARCH", "alien")
	var gotGoflags, gotGOOS, gotGOARCH string
	for _, item := range buildEnvironment("darwin", "arm64") {
		if strings.Contains(item, "outside.json") || strings.Contains(item, "alien") {
			t.Fatal(item)
		}
		if value, ok := strings.CutPrefix(item, "GOFLAGS="); ok {
			gotGoflags = value
		}
		if value, ok := strings.CutPrefix(item, "GOOS="); ok {
			gotGOOS = value
		}
		if value, ok := strings.CutPrefix(item, "GOARCH="); ok {
			gotGOARCH = value
		}
	}
	if gotGoflags != "" || gotGOOS != "darwin" || gotGOARCH != "arm64" {
		t.Fatalf("got GOFLAGS=%q GOOS=%q GOARCH=%q", gotGoflags, gotGOOS, gotGOARCH)
	}
	t.Setenv("GOFLAGS", "-overlay=outside.json -modcacherw -race")
	gotGoflags = ""
	for _, item := range buildEnvironment("linux", "amd64") {
		if strings.Contains(item, "outside.json") || strings.Contains(item, "-race") {
			t.Fatal(item)
		}
		if value, ok := strings.CutPrefix(item, "GOFLAGS="); ok {
			gotGoflags = value
		}
	}
	if gotGoflags != "-modcacherw" {
		t.Fatalf("GOFLAGS = %q, want -modcacherw", gotGoflags)
	}
	if err := buildAssets("", "", "", "", "", kindCLI, defaultCLITargets); err == nil {
		t.Fatal("missing identity accepted")
	}
	if err := buildAssets("src", "zip", t.TempDir(), "v0.1.0", "deadbeef", "invalid", defaultCLITargets); err == nil {
		t.Fatal("unsupported kind accepted")
	}
}

func TestBuildCLIAssetsPackagesUnixAndWindowsWithoutRelay(t *testing.T) {
	source := t.TempDir()
	files := map[string]string{
		"go.mod":                               "module releaseassets.fixture\n\ngo 1.23\n",
		"cmd/wind/main.go":                     "package main\nfunc main() {}\n",
		"LICENSE":                              "AGPL-3.0-or-later\n",
		"NOTICE":                               "WindShare\n",
		"docs/installation.md":                 "# Install\n",
		"third_party/pion/README.md":           "pion\n",
		"third_party/pion/manifest.json":       "{}\n",
		"third_party/pion/sctp/LICENSE":        "MIT\n",
		"scripts/install/install.sh":           "#!/usr/bin/env bash\n",
		"scripts/install/windows/install.ps1":  "# ps1\n",
		"scripts/install/windows/network.psm1": "# psm1\n",
	}
	for rel, content := range files {
		full := filepath.Join(source, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sourceZip := filepath.Join(t.TempDir(), "source.zip")
	if err := os.WriteFile(sourceZip, []byte("verified-source-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "assets")
	targets := []releaseTarget{
		{goos: "darwin", goarch: "arm64"},
		{goos: "windows", goarch: "amd64"},
	}
	if err := buildAssets(source, sourceZip, out, "v0.2.0", strings.Repeat("a", 40), kindCLI, targets); err != nil {
		t.Fatal(err)
	}

	tarEntries := readTarGzEntries(t, filepath.Join(out, "windshare-v0.2.0-darwin-arm64.tar.gz"))
	for _, want := range []string{
		"windshare-v0.2.0/wind",
		"windshare-v0.2.0/scripts/install/install.sh",
		"windshare-v0.2.0/VERSION",
		"windshare-v0.2.0/LICENSE",
	} {
		if _, ok := tarEntries[want]; !ok {
			t.Fatalf("darwin tar.gz missing %s: %v", want, tarEntries)
		}
	}
	if _, hasRelay := tarEntries["windshare-v0.2.0/wsrelay"]; hasRelay {
		t.Fatal("CLI archive unexpectedly bundled wsrelay")
	}
	if tarEntries["windshare-v0.2.0/wind"] != 0o755 || tarEntries["windshare-v0.2.0/scripts/install/install.sh"] != 0o755 {
		t.Fatalf("unexpected unix executable modes: %+v", tarEntries)
	}

	zipReader, err := zip.OpenReader(filepath.Join(out, "windshare-v0.2.0-windows-amd64.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer zipReader.Close()
	zipNames := make(map[string]struct{}, len(zipReader.File))
	for _, entry := range zipReader.File {
		zipNames[entry.Name] = struct{}{}
	}
	for _, want := range []string{
		"windshare-v0.2.0/wind.exe",
		"windshare-v0.2.0/scripts/install/windows/install.ps1",
		"windshare-v0.2.0/scripts/install/windows/network.psm1",
		"windshare-v0.2.0/VERSION",
	} {
		if _, ok := zipNames[want]; !ok {
			t.Fatalf("windows zip missing %s", want)
		}
	}
	if _, hasRelay := zipNames["windshare-v0.2.0/wsrelay.exe"]; hasRelay {
		t.Fatal("Windows CLI archive unexpectedly bundled wsrelay.exe")
	}

	sumsBytes, err := os.ReadFile(filepath.Join(out, "SHA256SUMS-cli"))
	if err != nil {
		t.Fatal(err)
	}
	parsed := parseChecksumLinesForTest(t, string(sumsBytes))
	for _, name := range []string{
		"windshare-v0.2.0-darwin-arm64.tar.gz",
		"windshare-v0.2.0-windows-amd64.zip",
		"windshare-v0.2.0-source.zip",
	} {
		if digest, ok := parsed[name]; !ok || len(digest) != 64 {
			t.Fatalf("SHA256SUMS-cli missing valid digest for %s: %q", name, digest)
		}
	}
}

func parseChecksumLinesForTest(t *testing.T, content string) map[string]string {
	t.Helper()
	parsed := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected checksum line: %q", line)
		}
		parsed[fields[1]] = fields[0]
	}
	return parsed
}
