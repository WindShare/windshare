package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderHomebrewFormula(t *testing.T) {
	sumsText := strings.Join([]string{
		strings.Repeat("a", 64) + "  windshare-cli-v0.2.0-darwin-x64.tar.gz",
		strings.Repeat("b", 64) + " *windshare-cli-v0.2.0-darwin-arm64.tar.gz",
		strings.Repeat("c", 64) + "  windshare-cli-v0.2.0-linux-x64.tar.gz",
		strings.Repeat("d", 64) + "  windshare-cli-v0.2.0-linux-arm64.tar.gz",
		strings.Repeat("e", 64) + "  windshare-cli-v0.2.0-windows-x64.zip",
		strings.Repeat("f", 64) + "  wsrelay-v0.2.0-linux-amd64.tar.gz",
		strings.Repeat("9", 64) + "  wsrelay-v0.2.0-linux-arm64.tar.gz",
	}, "\n") + "\n"

	dir := t.TempDir()
	sumsPath := filepath.Join(dir, "SHA256SUMS")
	outPath := filepath.Join(dir, "Formula", "wind.rb")
	if err := os.WriteFile(sumsPath, []byte(sumsText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeHomebrewFormula("v0.2.0", "WindShare/windshare", sumsPath, outPath); err != nil {
		t.Fatal(err)
	}
	renderedBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	rendered := string(renderedBytes)
	for _, want := range []string{
		`class Wind < Formula`,
		`version "0.2.0"`,
		`license "AGPL-3.0-or-later"`,
		`url "https://github.com/WindShare/windshare/releases/download/v0.2.0/windshare-cli-v0.2.0-darwin-arm64.tar.gz"`,
		`sha256 "` + strings.Repeat("b", 64) + `"`,
		`url "https://github.com/WindShare/windshare/releases/download/v0.2.0/windshare-cli-v0.2.0-darwin-x64.tar.gz"`,
		`sha256 "` + strings.Repeat("a", 64) + `"`,
		`url "https://github.com/WindShare/windshare/releases/download/v0.2.0/windshare-cli-v0.2.0-linux-arm64.tar.gz"`,
		`sha256 "` + strings.Repeat("d", 64) + `"`,
		`url "https://github.com/WindShare/windshare/releases/download/v0.2.0/windshare-cli-v0.2.0-linux-x64.tar.gz"`,
		`sha256 "` + strings.Repeat("c", 64) + `"`,
		`bin.install "wind"`,
		`assert_match "wind v#{version} (", shell_output("#{bin}/wind --version")`,
		`shell_output("#{bin}/wind --help 2>&1")`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered formula missing %q:\n%s", want, rendered)
		}
	}
}

func TestRenderHomebrewFormulaRejectsInvalidInputs(t *testing.T) {
	validSums := map[string]string{
		"windshare-cli-v0.2.0-darwin-arm64.tar.gz": strings.Repeat("b", 64),
		"windshare-cli-v0.2.0-darwin-x64.tar.gz":   strings.Repeat("a", 64),
		"windshare-cli-v0.2.0-linux-arm64.tar.gz":  strings.Repeat("d", 64),
		"windshare-cli-v0.2.0-linux-x64.tar.gz":    strings.Repeat("c", 64),
	}

	for _, badVersion := range []string{"0.2.0", "v01.2.0", "v0.02.0", "v0.2.00", "v0.2"} {
		if _, err := renderHomebrewFormula(badVersion, "WindShare/windshare", validSums); err == nil {
			t.Fatalf("accepted invalid version %q", badVersion)
		}
	}
	if _, err := renderHomebrewFormula("v0.2.0", "WindShare/windshare;evil", validSums); err == nil {
		t.Fatal("accepted unsafe repository name")
	}

	incomplete := map[string]string{
		"windshare-cli-v0.2.0-darwin-arm64.tar.gz": strings.Repeat("b", 64),
	}
	if _, err := renderHomebrewFormula("v0.2.0", "WindShare/windshare", incomplete); err == nil {
		t.Fatal("accepted missing platform checksum")
	}

	if _, err := parseSHA256Sums([]byte("not-hex  windshare-cli-v0.2.0-darwin-arm64.tar.gz\n")); err == nil {
		t.Fatal("accepted invalid hex digest")
	}
	dup := strings.Repeat("a", 64) + "  same.tar.gz\n" + strings.Repeat("b", 64) + " *same.tar.gz\n"
	if _, err := parseSHA256Sums([]byte(dup)); err == nil {
		t.Fatal("accepted duplicate checksum entry")
	}
}
