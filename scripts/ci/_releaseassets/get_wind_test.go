package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRemoteReleaseInstallerVerifiesChecksumAndInstalls(t *testing.T) {
	shell := locatePOSIXShellForTest(t)
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.ToSlash(filepath.Join(repository, "scripts", "install", "get-wind.sh"))

	const version = "v0.2.1"
	const archiveFilename = "windshare-v0.2.1-darwin-arm64.tar.gz"

	payloadDir := t.TempDir()
	wantBinary := "#!/usr/bin/env sh\necho WIND_INSTALLED_OK\n"
	if err := os.WriteFile(filepath.Join(payloadDir, "wind"), []byte(wantBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(t.TempDir(), archiveFilename)
	if err := archiveTarGz(archivePath, payloadDir, "windshare-"+version+"/", map[string]struct{}{"wind": {}}); err != nil {
		t.Fatal(err)
	}
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archiveBytes)
	validSums := hex.EncodeToString(digest[:]) + "  " + archiveFilename + "\n"

	currentSums := validSums
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+version, http.StatusFound)
		case "/releases/tag/" + version:
			w.WriteHeader(http.StatusOK)
		case "/download/" + version + "/" + archiveFilename:
			_, _ = w.Write(archiveBytes)
		case "/download/" + version + "/SHA256SUMS":
			_, _ = w.Write([]byte(currentSums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runInstaller := func(dest string, extraEnv []string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmdArgs := append([]string{script, "--dir", filepath.ToSlash(dest), "--base-url", server.URL + "/download"}, args...)
		cmd := exec.CommandContext(ctx, shell, cmdArgs...)
		cmd.Env = append(os.Environ(),
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_LATEST_URL="+server.URL+"/releases/latest",
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("explicit version installs and verifies checksum", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runInstaller(dest, nil, "--version", version)
		if err != nil {
			t.Fatalf("get-wind.sh failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(filepath.Join(dest, "wind"))
		if err != nil || string(got) != wantBinary {
			t.Fatalf("installed wind = %q, %v", got, err)
		}
		if !strings.Contains(out, "darwin/arm64") {
			t.Fatalf("expected platform summary in output:\n%s", out)
		}
	})

	t.Run("resolves latest release via redirect", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runInstaller(dest, nil)
		if err != nil {
			t.Fatalf("latest resolution failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(filepath.Join(dest, "wind"))
		if err != nil || string(got) != wantBinary {
			t.Fatalf("installed wind = %q, %v", got, err)
		}
	})

	t.Run("fails closed on checksum mismatch and preserves existing binary", func(t *testing.T) {
		dest := t.TempDir()
		existing := filepath.Join(dest, "wind")
		if err := os.WriteFile(existing, []byte("PREVIOUS"), 0o755); err != nil {
			t.Fatal(err)
		}
		currentSums = strings.Repeat("0", 64) + "  " + archiveFilename + "\n"
		defer func() { currentSums = validSums }()

		out, err := runInstaller(dest, nil, "--version", version)
		if err == nil {
			t.Fatalf("expected checksum mismatch failure, got success:\n%s", out)
		}
		if !strings.Contains(out, "SHA-256 mismatch") {
			t.Fatalf("unexpected error output:\n%s", out)
		}
		assertInstallerFile(t, existing, "PREVIOUS")
	})

	t.Run("fails closed when checksum entry is missing", func(t *testing.T) {
		dest := t.TempDir()
		currentSums = strings.Repeat("a", 64) + "  windshare-v0.2.1-linux-amd64.tar.gz\n"
		defer func() { currentSums = validSums }()

		out, err := runInstaller(dest, nil, "--version", version)
		if err == nil {
			t.Fatalf("expected missing checksum failure, got success:\n%s", out)
		}
		if !strings.Contains(out, "does not contain a unique entry") {
			t.Fatalf("unexpected error output:\n%s", out)
		}
	})

	t.Run("rejects malformed version and unsupported platform", func(t *testing.T) {
		dest := t.TempDir()
		if _, err := runInstaller(dest, nil, "--version", "../v0.2.1"); err == nil {
			t.Fatal("accepted malformed version")
		}
		if _, err := runInstaller(dest, []string{"WINDSHARE_OS=plan9"}, "--version", version); err == nil {
			t.Fatal("accepted unsupported OS")
		}
		if _, err := runInstaller(dest, []string{"WINDSHARE_ARCH=mips"}, "--version", version); err == nil {
			t.Fatal("accepted unsupported architecture")
		}
	})
}

func locatePOSIXShellForTest(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		sh := filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "sh.exe")
		if _, err := os.Stat(sh); err != nil {
			t.Skip("Git POSIX sh.exe unavailable on this Windows host:", err)
		}
		return sh
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal("POSIX sh required:", err)
	}
	return sh
}
