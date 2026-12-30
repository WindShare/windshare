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
	const archiveFilename = "windshare-cli-v0.2.1-darwin-arm64.tar.gz"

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

	baseEnv := func(home string, extraEnv ...string) []string {
		env := filterEnvKeys(cleanLoopbackEnv(os.Environ()), "HOME", "ZDOTDIR", "XDG_CONFIG_HOME", "WINDSHARE_NO_MODIFY_PATH")
		if home != "" {
			env = append(env, "HOME="+filepath.ToSlash(home))
		}
		return append(env, extraEnv...)
	}

	runInstaller := func(t *testing.T, dest string, extraEnv []string, args ...string) (string, error) {
		t.Helper()
		env := baseEnv(t.TempDir(),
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
		out, err := runInstaller(t, dest, nil, "--version", version)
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

		out, err := runInstaller(t, dest, nil, "--version", version)
		if err != nil {
			t.Fatalf("installer failed without trailing newline: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("resolves latest release via redirect", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runInstaller(t, dest, nil)
		if err != nil {
			t.Fatalf("latest resolution failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("resolves latest release from mirror without contacting GitHub", func(t *testing.T) {
		dest := t.TempDir()
		serveMirrorLatest = true
		defer func() { serveMirrorLatest = false }()

		env := baseEnv(t.TempDir(),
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
		out, err := runInstaller(t, dest, []string{"WINDSHARE_LATEST_URL=" + server.URL + "/missing"})
		if err == nil {
			t.Fatalf("expected latest resolution failure, got success:\n%s", out)
		}
		if !strings.Contains(out, "--version vX.Y.Z") {
			t.Fatalf("expected --version mirror hint in error output:\n%s", out)
		}
	})

	t.Run("supports --dir when HOME is unset", func(t *testing.T) {
		dest := t.TempDir()
		env := baseEnv("", "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64")
		out, err := runScript(script, env, "--dir", filepath.ToSlash(dest), "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("installer failed with unset HOME and explicit --dir: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
	})

	t.Run("supports hosted copy with stamped download base and idempotently updates zshrc", func(t *testing.T) {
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

		home := t.TempDir()
		zshrc := filepath.Join(home, ".zshrc")
		// Seed without trailing newline to verify clean line separation.
		if err := os.WriteFile(zshrc, []byte("# existing zsh config"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := baseEnv(home,
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_REPO=invalid/must-not-be-called",
			"SHELL=/bin/zsh",
		)
		out, err := runScript(filepath.ToSlash(hostedPath), env)
		if err != nil {
			t.Fatalf("hosted get-wind.sh failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(home, ".local", "bin", "wind"), wantBinary)
		wantProfile := "# existing zsh config\nexport PATH=\"$HOME/.local/bin:$PATH\"\n"
		assertInstallerFile(t, zshrc, wantProfile)
		if !strings.Contains(out, "Added ~/.local/bin to PATH in ~/.zshrc.") {
			t.Fatalf("expected zshrc update confirmation in output:\n%s", out)
		}

		// Re-running must stay idempotent and never append a duplicate PATH entry.
		secondOut, err := runScript(filepath.ToSlash(hostedPath), env)
		if err != nil {
			t.Fatalf("second hosted get-wind.sh run failed: %v\n%s", err, secondOut)
		}
		assertInstallerFile(t, zshrc, wantProfile)
		if !strings.Contains(secondOut, "~/.local/bin is already configured in ~/.zshrc.") {
			t.Fatalf("expected already-configured message on rerun:\n%s", secondOut)
		}
	})

	t.Run("hosted script falls back to GitHub download base when mirror latest is unavailable", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join(repository, "scripts", "install", "get-wind.sh"))
		if err != nil {
			t.Fatal(err)
		}
		hosted := strings.Replace(string(raw), `DEFAULT_DOWNLOAD_BASE=""`, `DEFAULT_DOWNLOAD_BASE="https://mirror.example/downloads"`, 1)
		hostedPath := filepath.Join(t.TempDir(), "get-wind.sh")
		if err := os.WriteFile(hostedPath, []byte(hosted), 0o755); err != nil {
			t.Fatal(err)
		}

		// Intercept curl on PATH to simulate an unsynced mirror (/latest -> 404)
		// and verify both latest probe and archive download switch to GitHub Releases.
		realCurl, err := exec.LookPath("curl")
		if err != nil {
			t.Fatalf("locate curl: %v", err)
		}
		shimDir := t.TempDir()
		logFile := filepath.Join(shimDir, "curl-urls.log")
		// Rewrite only the URL argument while forwarding all curl flags to real curl.
		curlWrapper := "#!/usr/bin/env sh\n" +
			"set -eu\n" +
			"i=1\n" +
			"n=$#\n" +
			"while [ \"$i\" -le \"$n\" ]; do\n" +
			"  arg=\"$1\"\n" +
			"  shift\n" +
			"  case \"$arg\" in\n" +
			"    https://mirror.example/downloads/latest)\n" +
			"      printf '%s\\n' \"$arg\" >> \"" + filepath.ToSlash(logFile) + "\"\n" +
			"      exit 22\n" +
			"      ;;\n" +
			"    https://github.com/WindShare/windshare/releases/latest)\n" +
			"      printf '%s\\n' \"$arg\" >> \"" + filepath.ToSlash(logFile) + "\"\n" +
			"      arg=\"" + server.URL + "/releases/latest\"\n" +
			"      ;;\n" +
			"    https://github.com/WindShare/windshare/releases/download/*)\n" +
			"      printf '%s\\n' \"$arg\" >> \"" + filepath.ToSlash(logFile) + "\"\n" +
			"      suffix=\"${arg#https://github.com/WindShare/windshare/releases/download/}\"\n" +
			"      arg=\"" + server.URL + "/download/${suffix}\"\n" +
			"      ;;\n" +
			"    https://mirror.example/*)\n" +
			"      printf '%s\\n' \"$arg\" >> \"" + filepath.ToSlash(logFile) + "\"\n" +
			"      exit 98\n" +
			"      ;;\n" +
			"  esac\n" +
			"  set -- \"$@\" \"$arg\"\n" +
			"  i=$((i + 1))\n" +
			"done\n" +
			"exec \"" + filepath.ToSlash(realCurl) + "\" \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shimDir, "curl"), []byte(curlWrapper), 0o755); err != nil {
			t.Fatal(err)
		}

		dest := t.TempDir()
		posixShimDirOut, err := exec.Command(shell, "-c", `cd -- "$1" && pwd -P`, "_", filepath.ToSlash(shimDir)).Output()
		if err != nil {
			t.Fatalf("resolve shim dir: %v", err)
		}
		posixShimDir := strings.TrimSpace(string(posixShimDirOut))
		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-c", `PATH="$1:$PATH" "$2" --dir "$3" --no-modify-path`,
			"_", posixShimDir, filepath.ToSlash(hostedPath), filepath.ToSlash(dest))
		cmd.Env = baseEnv(t.TempDir(), "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hosted cold-start fallback failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
		logged, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		wantUrls := strings.Join([]string{
			"https://mirror.example/downloads/latest",
			"https://github.com/WindShare/windshare/releases/latest",
			"https://github.com/WindShare/windshare/releases/download/" + version + "/SHA256SUMS",
			"https://github.com/WindShare/windshare/releases/download/" + version + "/" + archiveFilename,
		}, "\n") + "\n"
		if string(logged) != wantUrls {
			t.Fatalf("fallback URLs =\n%s\nwant:\n%s", string(logged), wantUrls)
		}
	})

	t.Run("selects the published CLI from a retained mirror release", func(t *testing.T) {
		const linux = "windshare-v0.2.1-linux-amd64.tar.gz"
		const mac = "windshare-v0.2.1-darwin-arm64.tar.gz"
		sum := hex.EncodeToString(digest[:])
		sums := sum + "  " + linux + "\n" + sum + " *" + mac + "\r\n" +
			strings.Repeat("0", 64) + "  windshare-desktop-v0.2.1-linux-amd64.tar.gz\n"
		mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/latest":
				_, _ = w.Write([]byte(version))
			case "/" + version + "/SHA256SUMS":
				_, _ = w.Write([]byte(sums))
			case "/" + version + "/" + linux, "/" + version + "/" + mac:
				_, _ = w.Write(archiveBytes)
			default:
				t.Errorf("unexpected request to %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer mirror.Close()

		for _, tc := range []struct {
			os, arch, name string
			args           []string
		}{
			{"linux", "x86_64", linux, nil},
			{"darwin", "arm64", mac, []string{"--version", version}},
		} {
			dest := t.TempDir()
			env := baseEnv(t.TempDir(), "WINDSHARE_OS="+tc.os, "WINDSHARE_ARCH="+tc.arch)
			args := []string{"--dir", filepath.ToSlash(dest), "--base-url", mirror.URL, "--no-modify-path"}
			out, err := runScript(script, env, append(args, tc.args...)...)
			if err != nil || !strings.Contains(out, mirror.URL+"/"+version+"/"+tc.name) {
				t.Fatalf("select %s: %v\n%s", tc.name, err, out)
			}
			assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
		}
	})

	t.Run("targets bash_profile on macOS, bashrc on Linux, and conf.d on fish", func(t *testing.T) {
		linuxArchiveName := "windshare-cli-" + version + "-linux-x64.tar.gz"
		linuxArchivePath := filepath.Join(t.TempDir(), linuxArchiveName)
		if err := archiveTarGz(linuxArchivePath, payloadDir, "windshare-"+version+"/", map[string]struct{}{"wind": {}}); err != nil {
			t.Fatal(err)
		}
		linuxBytes, err := os.ReadFile(linuxArchivePath)
		if err != nil {
			t.Fatal(err)
		}
		linuxDigest := sha256.Sum256(linuxBytes)
		linuxSums := validSums + hex.EncodeToString(linuxDigest[:]) + "  " + linuxArchiveName + "\n"
		multiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/download/" + version + "/" + archiveFilename:
				_, _ = w.Write(archiveBytes)
			case "/download/" + version + "/" + linuxArchiveName:
				_, _ = w.Write(linuxBytes)
			case "/download/" + version + "/SHA256SUMS":
				_, _ = w.Write([]byte(linuxSums))
			default:
				http.NotFound(w, r)
			}
		}))
		defer multiServer.Close()

		macHome := t.TempDir()
		macEnv := baseEnv(macHome, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/bash")
		out, err := runScript(script, macEnv, "--base-url", multiServer.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("macOS bash install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(macHome, ".bash_profile"), "export PATH=\"$HOME/.local/bin:$PATH\"\n")
		if _, err := os.Stat(filepath.Join(macHome, ".bashrc")); !os.IsNotExist(err) {
			t.Fatalf("macOS bash install should not create ~/.bashrc (stat err=%v)", err)
		}

		linuxHome := t.TempDir()
		linuxEnv := baseEnv(linuxHome, "WINDSHARE_OS=linux", "WINDSHARE_ARCH=amd64", "SHELL=/bin/bash")
		out, err = runScript(script, linuxEnv, "--base-url", multiServer.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("Linux bash install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(linuxHome, ".bashrc"), "export PATH=\"$HOME/.local/bin:$PATH\"\n")

		fishHome := t.TempDir()
		fishEnv := baseEnv(fishHome, "WINDSHARE_OS=linux", "WINDSHARE_ARCH=x64", "SHELL=/usr/bin/fish")
		out, err = runScript(script, fishEnv, "--base-url", multiServer.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("fish install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(fishHome, ".config", "fish", "conf.d", "wind.fish"), "fish_add_path --path \"$HOME/.local/bin\"\n")
	})

	t.Run("macOS bash preserves existing bash_login or profile precedence without shadowing", func(t *testing.T) {
		const pathLine = "export PATH=\"$HOME/.local/bin:$PATH\"\n"
		cases := []struct {
			name        string
			existing    []string
			wantTarget  string
			mustNotMake []string
			checkHint   bool
			checkRerun  bool
		}{
			{
				name:        "updates existing profile without creating bash_profile",
				existing:    []string{".profile"},
				wantTarget:  ".profile",
				mustNotMake: []string{".bash_profile", ".bash_login"},
				checkHint:   true,
				checkRerun:  true,
			},
			{
				name:        "prefers bash_login over profile without creating bash_profile",
				existing:    []string{".bash_login", ".profile"},
				wantTarget:  ".bash_login",
				mustNotMake: []string{".bash_profile"},
			},
			{
				name:       "prefers bash_profile when all login profiles exist",
				existing:   []string{".bash_profile", ".bash_login", ".profile"},
				wantTarget: ".bash_profile",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				for _, name := range tc.existing {
					seed := "# existing " + name + "\n"
					if err := os.WriteFile(filepath.Join(home, name), []byte(seed), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				env := baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/bash")

				if tc.checkHint {
					// Verify --no-modify-path hints the active login profile rather than suggesting a shadowing file.
					hintOut, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version, "--no-modify-path")
					if err != nil {
						t.Fatalf("--no-modify-path failed: %v\n%s", err, hintOut)
					}
					if !strings.Contains(hintOut, ">> ~/"+tc.wantTarget) {
						t.Fatalf("expected manual hint for ~/%s, got:\n%s", tc.wantTarget, hintOut)
					}
					for _, name := range tc.existing {
						assertInstallerFile(t, filepath.Join(home, name), "# existing "+name+"\n")
					}
				}

				out, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version)
				if err != nil {
					t.Fatalf("macOS bash install failed: %v\n%s", err, out)
				}
				if !strings.Contains(out, "Added ~/.local/bin to PATH in ~/"+tc.wantTarget+".") {
					t.Fatalf("expected confirmation for ~/%s, got:\n%s", tc.wantTarget, out)
				}
				for _, name := range tc.existing {
					want := "# existing " + name + "\n"
					if name == tc.wantTarget {
						want += pathLine
					}
					assertInstallerFile(t, filepath.Join(home, name), want)
				}
				for _, absent := range tc.mustNotMake {
					if _, err := os.Stat(filepath.Join(home, absent)); !os.IsNotExist(err) {
						t.Fatalf("installer unexpectedly created ~/%s (stat err=%v)", absent, err)
					}
				}

				if tc.checkRerun {
					rerunOut, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version)
					if err != nil {
						t.Fatalf("rerun failed: %v\n%s", err, rerunOut)
					}
					if !strings.Contains(rerunOut, "~/.local/bin is already configured in ~/"+tc.wantTarget+".") {
						t.Fatalf("expected idempotent rerun message for ~/%s, got:\n%s", tc.wantTarget, rerunOut)
					}
					assertInstallerFile(t, filepath.Join(home, tc.wantTarget), "# existing "+tc.wantTarget+"\n"+pathLine)
				}
			})
		}
	})

	t.Run("respects --no-modify-path and WINDSHARE_NO_MODIFY_PATH without touching profiles", func(t *testing.T) {
		home := t.TempDir()
		env := baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/bash")
		out, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version, "--no-modify-path")
		if err != nil {
			t.Fatalf("--no-modify-path failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(home, ".local", "bin", "wind"), wantBinary)
		if _, err := os.Stat(filepath.Join(home, ".bash_profile")); !os.IsNotExist(err) {
			t.Fatalf("--no-modify-path unexpectedly created ~/.bash_profile (err=%v)", err)
		}
		if !strings.Contains(out, ">> ~/.bash_profile") {
			t.Fatalf("expected macOS bash_profile manual hint in output:\n%s", out)
		}

		envHome := t.TempDir()
		envOptOut := baseEnv(envHome, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh", "WINDSHARE_NO_MODIFY_PATH=1")
		out, err = runScript(script, envOptOut, "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("WINDSHARE_NO_MODIFY_PATH=1 failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(envHome, ".zshrc")); !os.IsNotExist(err) {
			t.Fatalf("WINDSHARE_NO_MODIFY_PATH=1 unexpectedly created ~/.zshrc (err=%v)", err)
		}
		if !strings.Contains(out, ">> ~/.zshrc") {
			t.Fatalf("expected zshrc manual hint in output:\n%s", out)
		}

		fishHome := t.TempDir()
		fishOptOut := baseEnv(fishHome, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/usr/bin/fish")
		out, err = runScript(script, fishOptOut, "--base-url", server.URL+"/download", "--version", version, "--no-modify-path")
		if err != nil {
			t.Fatalf("fish --no-modify-path failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(fishHome, ".config", "fish", "conf.d", "wind.fish")); !os.IsNotExist(err) {
			t.Fatalf("fish --no-modify-path unexpectedly created wind.fish (err=%v)", err)
		}
		if !strings.Contains(out, `fish_add_path --path "$HOME/.local/bin"`) || !strings.Contains(out, `fish_add_path "$HOME/.local/bin"`) {
			t.Fatalf("expected session and persistent fish hints in output:\n%s", out)
		}
	})

	t.Run("avoids unsafe shell snippets when --dir contains shell metacharacters", func(t *testing.T) {
		home := t.TempDir()
		// Use '$' rather than '\'' so Windows MSYS2 sh.exe argv parsing preserves subsequent flags.
		unsafeDir := filepath.Join(t.TempDir(), "dir$dollar")
		env := baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh")
		out, err := runScript(script, env, "--dir", filepath.ToSlash(unsafeDir), "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("unsafe --dir install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(unsafeDir, "wind"), wantBinary)
		if _, err := os.Stat(filepath.Join(home, ".zshrc")); !os.IsNotExist(err) {
			t.Fatalf("unsafe --dir unexpectedly created ~/.zshrc (err=%v)", err)
		}
		if !strings.Contains(out, "to your PATH manually.") || strings.Contains(out, "echo '") || strings.Contains(out, "export PATH=") {
			t.Fatalf("expected plain manual PATH reminder without unescaped shell snippet:\n%s", out)
		}
	})

	t.Run("skips profile updates when symlinked install directory is already on PATH", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real-bin")
		linkDir := filepath.Join(root, "link-bin")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlinks unavailable in this environment: %v", err)
		}
		posixLinkOut, err := exec.Command(shell, "-c", `cd -- "$1" && pwd -L`, "_", filepath.ToSlash(linkDir)).Output()
		if err != nil {
			t.Fatalf("resolve logical POSIX link dir: %v", err)
		}
		posixLinkDir := strings.TrimSpace(string(posixLinkOut))
		home := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-c", `PATH="$1:$PATH" "$2" --dir "$1" --base-url "$3" --version "$4"`,
			"_", posixLinkDir, script, server.URL+"/download", version)
		cmd.Env = baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("symlinked already-on-PATH install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(realDir, "wind"), wantBinary)
		if _, err := os.Stat(filepath.Join(home, ".zshrc")); !os.IsNotExist(err) {
			t.Fatalf("installer modified ~/.zshrc even though symlinked bin dir was on PATH (err=%v)", err)
		}
		if strings.Contains(string(out), "PATH") {
			t.Fatalf("unexpected PATH message when symlinked bin dir is already on PATH:\n%s", out)
		}
	})

	t.Run("skips profile updates when install directory is already on PATH", func(t *testing.T) {
		home := t.TempDir()
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Resolve the POSIX path string inside the target shell so PATH matches on both Unix and Windows Git sh.
		resolvedOut, err := exec.Command(shell, "-c", `cd -- "$1" && pwd -P`, "_", filepath.ToSlash(binDir)).Output()
		if err != nil {
			t.Fatalf("resolve POSIX bin dir: %v", err)
		}
		posixBinDir := strings.TrimSpace(string(resolvedOut))
		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-c", `PATH="$1:$PATH" "$2" --base-url "$3" --version "$4"`,
			"_", posixBinDir, script, server.URL+"/download", version)
		cmd.Env = baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("already-on-PATH install failed: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(binDir, "wind"), wantBinary)
		if _, err := os.Stat(filepath.Join(home, ".zshrc")); !os.IsNotExist(err) {
			t.Fatalf("installer modified ~/.zshrc even though bin dir was on PATH (err=%v)", err)
		}
		if strings.Contains(string(out), "PATH") {
			t.Fatalf("unexpected PATH message when bin dir is already on PATH:\n%s", out)
		}
	})

	t.Run("warns and falls back to PATH hint when profile target is unwritable", func(t *testing.T) {
		home := t.TempDir()
		// A directory at ~/.zshrc cannot be appended to on any OS, including Windows Git sh.
		if err := os.Mkdir(filepath.Join(home, ".zshrc"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh")
		out, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version)
		if err != nil {
			t.Fatalf("installer should succeed even when profile cannot be updated: %v\n%s", err, out)
		}
		assertInstallerFile(t, filepath.Join(home, ".local", "bin", "wind"), wantBinary)
		if !strings.Contains(out, "skipping PATH update") || !strings.Contains(out, "export PATH=") {
			t.Fatalf("expected graceful warning and fallback PATH hint:\n%s", out)
		}
	})

	t.Run("handles unset SHELL when printing PATH hint", func(t *testing.T) {
		dest := t.TempDir()
		env := filterEnvKeys(baseEnv(t.TempDir(), "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64"), "SHELL")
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

		out, err := runInstaller(t, dest, nil, "--version", version)
		if err == nil {
			t.Fatalf("expected checksum mismatch failure, got success:\n%s", out)
		}
		if !strings.Contains(out, "SHA-256 mismatch") {
			t.Fatalf("unexpected error output:\n%s", out)
		}
		assertInstallerFile(t, existing, "PREVIOUS")
	})

	t.Run("requires exactly one matching CLI across both naming schemes", func(t *testing.T) {
		defer func() { currentSums = validSums }()
		for _, sums := range []string{
			strings.Repeat("a", 64) + "  windshare-cli-v0.2.1-linux-x64.tar.gz\n",
			validSums + validSums,
			validSums + strings.Replace(validSums, "windshare-cli-", "windshare-", 1),
		} {
			currentSums = sums
			out, err := runInstaller(t, t.TempDir(), nil, "--version", version)
			if err == nil || !strings.Contains(out, "does not contain a unique entry") {
				t.Fatalf("expected selection failure for %q, got %v:\n%s", sums, err, out)
			}
		}
	})

	t.Run("ignores ambient CDPATH on relative --dir and preserves 0755 permissions under strict umask", func(t *testing.T) {
		workDir := t.TempDir()
		decoyRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(decoyRoot, "relbin"), 0o755); err != nil {
			t.Fatal(err)
		}
		posixDecoyOut, err := exec.Command(shell, "-c", `CDPATH='' cd -- "$1" && pwd -P`, "_", filepath.ToSlash(decoyRoot)).Output()
		if err != nil {
			t.Fatalf("resolve POSIX decoy root: %v", err)
		}
		cdpath := strings.TrimSpace(string(posixDecoyOut)) + ":."

		ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "-c", `umask 0077; "$1" --dir relbin --base-url "$2" --version "$3"`,
			"_", script, server.URL+"/download", version)
		cmd.Dir = workDir
		cmd.Env = baseEnv(t.TempDir(),
			"WINDSHARE_OS=darwin",
			"WINDSHARE_ARCH=arm64",
			"WINDSHARE_NO_MODIFY_PATH=1",
			"CDPATH="+cdpath,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("relative --dir install with CDPATH failed: %v\n%s", err, out)
		}
		installedPath := filepath.Join(workDir, "relbin", "wind")
		assertInstallerFile(t, installedPath, wantBinary)
		if _, err := os.Stat(filepath.Join(decoyRoot, "relbin", "wind")); !os.IsNotExist(err) {
			t.Fatalf("CDPATH hijacked installation into decoy directory (err=%v)", err)
		}
		entries, err := os.ReadDir(filepath.Join(workDir, "relbin"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "wind" {
			t.Fatalf("unexpected files left in install dir: %v", entries)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(installedPath)
			if err != nil {
				t.Fatal(err)
			}
			if gotMode := info.Mode().Perm(); gotMode != 0o755 {
				t.Fatalf("installed binary mode = %04o, want 0755", gotMode)
			}
		}
	})

	t.Run("normalizes trailing slash in HOME and falls back to root profile_parent", func(t *testing.T) {
		t.Run("trailing slash HOME", func(t *testing.T) {
			home := t.TempDir()
			env := baseEnv(home, "WINDSHARE_OS=darwin", "WINDSHARE_ARCH=arm64", "SHELL=/bin/zsh")
			for i, entry := range env {
				if strings.HasPrefix(entry, "HOME=") {
					env[i] = entry + "/"
				}
			}
			out, err := runScript(script, env, "--base-url", server.URL+"/download", "--version", version)
			if err != nil {
				t.Fatalf("trailing-slash HOME install failed: %v\n%s", err, out)
			}
			assertInstallerFile(t, filepath.Join(home, ".local", "bin", "wind"), wantBinary)
			assertInstallerFile(t, filepath.Join(home, ".zshrc"), "export PATH=\"$HOME/.local/bin:$PATH\"\n")
			if strings.Contains(out, "//.local/bin") {
				t.Fatalf("unexpected double slash in output:\n%s", out)
			}
		})

		// Exercise HOME=/ and ZDOTDIR=/ without touching the host root filesystem by
		// intercepting root/empty mkdir targets through a test-local mkdir shim.
		realMkdirOut, err := exec.Command(shell, "-c", "command -v mkdir").Output()
		if err != nil {
			t.Fatalf("locate mkdir in POSIX shell: %v", err)
		}
		realMkdir := strings.TrimSpace(string(realMkdirOut))
		shimDir := t.TempDir()
		shimScript := "#!/usr/bin/env sh\n" +
			"for arg in \"$@\"; do last=\"$arg\"; done\n" +
			"if [ \"$last\" = \"/\" ] || [ -z \"$last\" ] || [ \"$last\" = \"/.local/bin\" ] || [ \"$last\" = \"//.local/bin\" ]; then\n" +
			"  printf '%s\\n' \"$last\" >> \"$MKDIR_LOG\"\n" +
			"  exit 1\n" +
			"fi\n" +
			"exec \"" + realMkdir + "\" \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shimDir, "mkdir"), []byte(shimScript), 0o755); err != nil {
			t.Fatal(err)
		}
		posixShimOut, err := exec.Command(shell, "-c", `CDPATH='' cd -- "$1" && pwd -P`, "_", filepath.ToSlash(shimDir)).Output()
		if err != nil {
			t.Fatalf("resolve POSIX shim dir: %v", err)
		}
		posixShimDir := strings.TrimSpace(string(posixShimOut))

		t.Run("root ZDOTDIR profile_parent", func(t *testing.T) {
			logFile := filepath.Join(shimDir, "mkdir.log")
			dest := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
			defer cancel()
			// Set HOME=/ inside the POSIX shell so Git for Windows sh.exe does not
			// synthesize `//bin` (a slow UNC lookup) into PATH during startup.
			cmd := exec.CommandContext(ctx, shell, "-c", `HOME=/ ZDOTDIR=/ PATH="$1:$PATH" "$2" --dir "$3" --base-url "$4" --version "$5"`,
				"_", posixShimDir, script, filepath.ToSlash(dest), server.URL+"/download", version)
			cmd.Env = baseEnv(t.TempDir(),
				"SHELL=/bin/zsh",
				"WINDSHARE_OS=darwin",
				"WINDSHARE_ARCH=arm64",
				"MKDIR_LOG="+filepath.ToSlash(logFile),
			)
			rootProfileOut, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("ZDOTDIR=/ install should degrade gracefully to PATH hint: %v\n%s", err, rootProfileOut)
			}
			assertInstallerFile(t, filepath.Join(dest, "wind"), wantBinary)
			if !strings.Contains(string(rootProfileOut), "could not create /; skipping PATH update") {
				t.Fatalf("expected profile_parent fallback to '/', got:\n%s", rootProfileOut)
			}
		})

		t.Run("root HOME default install dir", func(t *testing.T) {
			homeLog := filepath.Join(shimDir, "home-mkdir.log")
			ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
			defer cancel()
			cmdHome := exec.CommandContext(ctx, shell, "-c", `HOME=/ PATH="$1:$PATH" "$2" --base-url "$3" --version "$4"`,
				"_", posixShimDir, script, server.URL+"/download", version)
			cmdHome.Env = baseEnv(t.TempDir(),
				"WINDSHARE_OS=darwin",
				"WINDSHARE_ARCH=arm64",
				"WINDSHARE_NO_MODIFY_PATH=1",
				"MKDIR_LOG="+filepath.ToSlash(homeLog),
			)
			_, _ = cmdHome.CombinedOutput()
			loggedBytes, err := os.ReadFile(homeLog)
			if err != nil {
				t.Fatalf("expected HOME=/ mkdir interception log: %v", err)
			}
			if got := strings.TrimSpace(string(loggedBytes)); got != "/.local/bin" {
				t.Fatalf("HOME=/ default install dir passed to mkdir = %q, want %q", got, "/.local/bin")
			}
		})
	})

	t.Run("rejects malformed version, leading zeroes, invalid opt-out, and unsupported platform", func(t *testing.T) {
		dest := t.TempDir()
		for _, bad := range []string{"../v0.2.1", "v01.2.1", "v0.02.1", "v0.2.01", "v1.2.3:4", "v1:2.3.4", "v1.2.3.4"} {
			out, err := runInstaller(t, dest, nil, "--version", bad)
			if err == nil {
				t.Fatalf("accepted invalid version %q", bad)
			}
			if !strings.Contains(out, "invalid version") {
				t.Fatalf("expected invalid version error for %q, got:\n%s", bad, out)
			}
		}
		if _, err := runInstaller(t, dest, []string{"WINDSHARE_NO_MODIFY_PATH=maybe"}, "--version", version); err == nil {
			t.Fatal("accepted invalid WINDSHARE_NO_MODIFY_PATH")
		}
		if _, err := runInstaller(t, dest, []string{"WINDSHARE_OS=plan9"}, "--version", version); err == nil {
			t.Fatal("accepted unsupported OS")
		}
		if _, err := runInstaller(t, dest, []string{"WINDSHARE_ARCH=mips"}, "--version", version); err == nil {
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

func filterEnvKeys(env []string, drop ...string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		skip := false
		for _, candidate := range drop {
			if strings.EqualFold(key, candidate) {
				skip = true
				break
			}
		}
		if !skip {
			filtered = append(filtered, entry)
		}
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
