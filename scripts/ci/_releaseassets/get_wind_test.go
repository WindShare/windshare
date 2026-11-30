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
	serveMirrorLatest := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+version, http.StatusFound)
		case "/releases/tag/" + version:
			w.WriteHeader(http.StatusOK)
		case "/download/latest":
			if !serveMirrorLatest {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(version + "\n"))
		case "/download/" + version + "/" + archiveFilename:
			_, _ = w.Write(archiveBytes)
		case "/download/" + version + "/SHA256SUMS":
			_, _ = w.Write([]byte(currentSums))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	runScript := func(scriptPath string, env []string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmdArgs := append([]string{scriptPath}, args...)
		cmd := exec.CommandContext(ctx, shell, cmdArgs...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	runInstaller := func(dest string, extraEnv []string, args ...string) (string, error) {
		env := append(cleanLoopbackEnv(os.Environ()),
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_LATEST_URL="+server.URL+"/releases/latest",
		)
		env = append(env, extraEnv...)
		cmdArgs := append([]string{"--dir", filepath.ToSlash(dest), "--base-url", server.URL + "/download"}, args...)
		return runScript(script, env, cmdArgs...)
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

	t.Run("handles SHA256SUMS without trailing newline", func(t *testing.T) {
		dest := t.TempDir()
		currentSums = strings.TrimSuffix(validSums, "\n")
		defer func() { currentSums = validSums }()

		out, err := runInstaller(dest, nil, "--version", version)
		if err != nil {
			t.Fatalf("installer failed without trailing newline: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("resolves latest release via redirect", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runInstaller(dest, nil)
		if err != nil {
			t.Fatalf("latest resolution failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("resolves latest release from mirror without contacting GitHub", func(t *testing.T) {
		dest := t.TempDir()
		serveMirrorLatest = true
		defer func() { serveMirrorLatest = false }()

		env := append(cleanLoopbackEnv(os.Environ()),
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_REPO=invalid/must-not-be-called",
		)
		out, err := runScript(script, env, "--dir", filepath.ToSlash(dest), "--base-url", server.URL+"/download")
		if err != nil {
			t.Fatalf("mirror latest resolution failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("suggests --version when mirror latest and fallback probe both fail", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runInstaller(dest, []string{"WINDSHARE_LATEST_URL=" + server.URL + "/missing"})
		if err == nil {
			t.Fatalf("expected latest resolution failure, got success:\n%s", out)
		}
		if !strings.Contains(out, "--version vX.Y.Z") {
			t.Fatalf("expected --version mirror hint in error output:\n%s", out)
		}
	})

	t.Run("supports --dir when HOME is unset", func(t *testing.T) {
		dest := t.TempDir()
		env := filterEnvKey(cleanLoopbackEnv(os.Environ()), "HOME")
		env = append(env, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64")
		out, err := runScript(script, env, "--dir", filepath.ToSlash(dest), "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("installer failed with unset HOME and explicit --dir: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("supports hosted copy with stamped download base resolving mirror latest without GitHub", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(repository, "scripts", "install", "get-wind.sh"))
		if err != nil {
			t.Fatal(err)
		}
		hosted := strings.Replace(string(raw), `DEFAULT_DOWNLOAD_BASE=""`, `DEFAULT_DOWNLOAD_BASE="`+server.URL+`/download"`, 1)
		hostedPath := filepath.Join(t.TempDir(), "get-wind.sh")
		if err := os.WriteFile(hostedPath, []byte(hosted), 0o755); err != nil {
			t.Fatal(err)
		}

		serveMirrorLatest = true
		defer func() { serveMirrorLatest = false }()

		dest := t.TempDir()
		env := append(cleanLoopbackEnv(os.Environ()),
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_REPO=invalid/must-not-be-called",
			"SHELL=/bin/zsh",
		)
		out, err := runScript(filepath.ToSlash(hostedPath), env, "--dir", filepath.ToSlash(dest))
		if err != nil {
			t.Fatalf("hosted get-wind.sh failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
		if !strings.Contains(out, ">> ~/.zshrc") {
			t.Fatalf("expected zsh persistence hint in output:\n%s", out)
		}
	})

	t.Run("handles unset SHELL when printing PATH hint", func(t *testing.T) {
		dest := t.TempDir()
		env := filterEnvKey(cleanLoopbackEnv(os.Environ()), "SHELL")
		env = append(env, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64")
		out, err := runScript(script, env, "--dir", filepath.ToSlash(dest), "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("installer failed with unset SHELL: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
		if !strings.Contains(out, "export PATH=") {
			t.Fatalf("expected PATH hint in output:\n%s", out)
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

	t.Run("rejects malformed version, leading zeroes, and unsupported platform", func(t *testing.T) {
		dest := t.TempDir()
		for _, bad := range []string{"../v0.2.1", "v01.2.1", "v0.02.1", "v0.2.01"} {
			if _, err := runInstaller(dest, nil, "--version", bad); err == nil {
				t.Fatalf("accepted invalid version %q", bad)
			}
		}
		if _, err := runInstaller(dest, []string{"WINDSHARE_OS=plan9"}, "--version", version); err == nil {
			t.Fatal("accepted unsupported OS")
		}
		if _, err := runInstaller(dest, []string{"WINDSHARE_ARCH=mips"}, "--version", version); err == nil {
			t.Fatal("accepted unsupported architecture")
		}
	})
}

// Local httptest servers must bypass developer HTTP(S)/ALL_PROXY settings.
func cleanLoopbackEnv(inherited []string) []string {
	filtered := make([]string, 0, len(inherited)+2)
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost")
}

func filterEnvKey(env []string, drop string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, drop) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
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
