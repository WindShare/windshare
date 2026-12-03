package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const installerTimeout = 60 * time.Second
const staleInstallerBinary = "STALE_UNTRACKED_BINARY"

type installerPlatform struct {
	name, shell, script, binary string
	powershell                  bool
}

func TestInstallersSourceAuthority(t *testing.T) {
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	platforms := availableInstallerPlatforms(t)
	for _, platform := range platforms {
		t.Run(platform.name, func(t *testing.T) {
			for _, scenario := range []string{"checkout", "source-bundle", "verification-failure", "build-failure", "binary-bundle", "missing-distribution"} {
				t.Run(scenario, func(t *testing.T) {
					testInstallerFixture(t, repository, platform, scenario, t.TempDir())
				})
			}
		})
	}
}

func TestPOSIXInstallerIgnoresCDPATH(t *testing.T) {
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	var posix installerPlatform
	found := false
	for _, platform := range availableInstallerPlatforms(t) {
		if !platform.powershell {
			posix = platform
			found = true
			break
		}
	}
	if !found {
		t.Skip("POSIX bash unavailable on this host")
	}

	root := t.TempDir()
	source := filepath.Join(root, "bundle")
	decoy := filepath.Join(root, "decoy")
	content, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(posix.script)))
	if err != nil {
		t.Fatal(err)
	}
	writeInstallerFixture(t, source, posix.script, string(content))
	writeInstallerFixture(t, source, posix.binary, "EXPECTED_BUNDLE_BINARY")
	// Plant matching relative paths under CDPATH to catch both directory hijacking
	// and POSIX `cd` stdout newline corruption.
	if err := os.MkdirAll(filepath.Join(decoy, "scripts", "install"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(decoy, "relbin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeInstallerFixture(t, decoy, posix.binary, "DECOY_BINARY")
	posixDecoyOut, err := exec.Command(posix.shell, "-c", `CDPATH='' cd -- "$1" && pwd -P`, "_", filepath.ToSlash(decoy)).Output()
	if err != nil {
		t.Fatalf("resolve POSIX decoy root: %v", err)
	}
	cdpath := strings.TrimSpace(string(posixDecoyOut)) + ":."

	ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, posix.shell, posix.script, "relbin")
	cmd.Dir = source
	cmd.Env = append(buildEnvironment(runtime.GOOS, runtime.GOARCH), "CDPATH="+cdpath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("relative install.sh with CDPATH failed: %v\n%s", err, out)
	}
	assertInstallerFile(t, filepath.Join(source, "relbin", posix.binary), "EXPECTED_BUNDLE_BINARY")
	if _, err := os.Stat(filepath.Join(decoy, "relbin", posix.binary)); !os.IsNotExist(err) {
		t.Fatalf("CDPATH hijacked install.sh destination into decoy directory (err=%v)", err)
	}
}

func testInstallerFixture(t *testing.T, repository string, platform installerPlatform, scenario, root string) {
	t.Helper()
	source := filepath.Join(root, "distribution with spaces")
	destination := filepath.Join(root, "installed app")
	state := filepath.Join(root, "private setup state")
	for _, path := range []string{platform.script, "scripts/install/windows/network.psm1"} {
		content, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		writeInstallerFixture(t, source, path, string(content))
	}
	sourceMode := scenario != "binary-bundle" && scenario != "missing-distribution"
	if scenario != "missing-distribution" {
		writeInstallerFixture(t, source, platform.binary, staleInstallerBinary)
	}
	if sourceMode {
		writeInstallerFixture(t, source, "go.mod", "module installer.fixture\n\ngo 1.23\n")
		writeInstallerFixture(t, source, "scripts/ci/_piondeps/main.go", installerVerifierFixture)
		writeInstallerFixture(t, source, "cmd/wind/main.go", "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"BUILT_FROM_SOURCE\") }\n")
	}
	if scenario == "checkout" {
		writeInstallerFixture(t, source, ".git/HEAD", "fixture checkout identity\n")
	}
	if scenario == "verification-failure" {
		writeInstallerFixture(t, source, "reject-verification", "")
	}
	if scenario == "build-failure" {
		writeInstallerFixture(t, source, "cmd/wind/main.go", "this cannot compile\n")
	}
	failure := scenario == "verification-failure" || scenario == "build-failure" || scenario == "missing-distribution"
	installed := filepath.Join(destination, platform.binary)
	if failure {
		writeInstallerFixture(t, destination, platform.binary, "PREVIOUS_INSTALLATION")
		writeInstallerFixture(t, state, "network-preference.json", "PREVIOUS_SETUP_STATE")
	}
	output, err := runInstallerFixture(t, platform, source, destination, state, "Ask")
	if failure {
		if err == nil {
			t.Fatalf("installation unexpectedly succeeded: %s", output)
		}
		assertInstallerFile(t, installed, "PREVIOUS_INSTALLATION")
		assertInstallerFile(t, filepath.Join(state, "network-preference.json"), "PREVIOUS_SETUP_STATE")
	} else {
		if err != nil {
			t.Fatalf("install: %v\n%s", err, output)
		}
		if sourceMode {
			command := exec.Command(installed)
			if platform.name == "posix" {
				command = exec.Command(platform.shell, "-c", `exec "$1"`, "installer-fixture", filepath.ToSlash(installed))
			}
			output, err := command.CombinedOutput()
			if err != nil || strings.TrimSpace(string(output)) != "BUILT_FROM_SOURCE" {
				t.Fatalf("installed source executable: %v, %s", err, output)
			}
		} else {
			assertInstallerFile(t, installed, staleInstallerBinary)
		}
		if platform.name == "windows" {
			statusPath := filepath.Join(state, "network-preference.json")
			if _, err := os.Stat(statusPath); !os.IsNotExist(err) {
				t.Fatalf("unattended installer saved a user choice: %v", err)
			}
			if scenario == "binary-bundle" {
				const preference = `{"schema":1,"choice":"skip"}`
				writeInstallerFixture(t, state, "network-preference.json", preference)
				output, err := runInstallerFixture(t, platform, source, destination, state, "Ask")
				if err != nil {
					t.Fatalf("reuse setup choice: %v\n%s", err, output)
				}
				assertInstallerFile(t, statusPath, preference)
			}
		}
	}
	if sourceMode {
		assertInstallerFile(t, filepath.Join(source, "verification-ran"), "GOWORK=off")
	}
}

func TestInstallersStampGitBuildIdentity(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is unavailable:", err)
	}
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	platforms := stampingInstallerPlatforms(t)

	// Git dirty/tag/nesting matrix coverage lives in scripts/ci/_windstamp; here
	// each installer shell proves end-to-end _windstamp -> go build -ldflags ->
	// internal/buildinfo wiring (while unstamped builds are covered by
	// TestInstallersSourceAuthority).
	for _, platform := range platforms {
		t.Run(platform.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			source := filepath.Join(root, "repo with spaces")
			destination := filepath.Join(root, "installed app")
			state := filepath.Join(root, "private setup state")

			for _, path := range []string{
				platform.script,
				"scripts/install/windows/network.psm1",
				"scripts/ci/_windstamp/main.go",
				"internal/buildinfo/buildinfo.go",
			} {
				content, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(path)))
				if err != nil {
					t.Fatal(err)
				}
				writeInstallerFixture(t, source, path, string(content))
			}
			writeInstallerFixture(t, source, "go.mod", "module github.com/windshare/windshare\n\ngo 1.24\n")
			writeInstallerFixture(t, source, "scripts/ci/_piondeps/main.go", installerCleanVerifierFixture)
			writeInstallerFixture(t, source, "cmd/wind/main.go", installerWindStampFixture)

			runInstallerGit(t, source, "init", "--quiet")
			runInstallerGit(t, source, "add", ".")
			runInstallerGit(t, source, "-c", "user.name=WindShare", "-c", "user.email=test@windshare.invalid", "commit", "--quiet", "-m", "fixture")
			headSHA := strings.TrimSpace(runInstallerGit(t, source, "rev-parse", "HEAD"))
			runInstallerGit(t, source, "tag", "v0.1.8")

			extraEnv := []string{
				"GIT_DIR=" + filepath.Join(root, "redirected.git"),
				"GIT_WORK_TREE=" + filepath.Join(root, "redirected-worktree"),
			}
			output, err := runInstallerFixture(t, platform, source, destination, state, "Skip", extraEnv...)
			if err != nil {
				t.Fatalf("install failed: %v\n%s", err, output)
			}
			installed := filepath.Join(destination, platform.binary)
			command := exec.Command(installed)
			if !platform.powershell {
				command = exec.Command(platform.shell, "-c", `exec "$1"`, "installer-fixture", filepath.ToSlash(installed))
			}
			gotBytes, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("run installed binary: %v\n%s", err, gotBytes)
			}
			want := "wind v0.1.8 (" + headSHA + ")"
			if got := strings.TrimSpace(string(gotBytes)); got != want {
				t.Fatalf("stamped build = %q, want %q", got, want)
			}
		})
	}
}

func availableInstallerPlatforms(t *testing.T) []installerPlatform {
	t.Helper()
	var platforms []installerPlatform
	if runtime.GOOS == "windows" {
		shell, err := exec.LookPath("pwsh")
		if err != nil {
			t.Fatal("Windows installer regression requires pwsh:", err)
		}
		platforms = append(platforms, installerPlatform{
			name: "windows", shell: shell, script: "scripts/install/windows/install.ps1", binary: "wind.exe", powershell: true,
		})
	}
	bash, err := exec.LookPath("bash")
	if runtime.GOOS == "windows" {
		bash = filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe")
		_, err = os.Stat(bash)
	}
	if err == nil {
		platforms = append(platforms, installerPlatform{
			name: "posix", shell: bash, script: "scripts/install/install.sh", binary: "wind",
		})
	} else if runtime.GOOS != "windows" {
		t.Fatal("POSIX installer regression requires bash:", err)
	} else {
		t.Log("POSIX cross-platform regression unavailable on this Windows host:", err)
	}
	return platforms
}

func stampingInstallerPlatforms(t *testing.T) []installerPlatform {
	t.Helper()
	platforms := availableInstallerPlatforms(t)
	if runtime.GOOS == "windows" {
		// Also verify built-in Windows PowerShell 5.1 so PS7-only APIs cannot break
		// source installations for users running default powershell.exe.
		if ps5, err := exec.LookPath("powershell"); err == nil {
			platforms = append(platforms, installerPlatform{
				name: "windows-ps5", shell: ps5, script: "scripts/install/windows/install.ps1", binary: "wind.exe", powershell: true,
			})
		}
	}
	return platforms
}

func runInstallerGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

const installerCleanVerifierFixture = `package main
import "os"
func main() {
	if os.Getenv("GOWORK") != "off" { panic("ambient workspace leaked") }
}
`

const installerWindStampFixture = `package main
import (
	"fmt"
	"github.com/windshare/windshare/internal/buildinfo"
)
func main() { fmt.Println(buildinfo.Current().FormatLine("wind")) }
`

const installerVerifierFixture = `package main
import ("os")
func main() {
	if os.Getenv("GOWORK") != "off" { panic("ambient workspace leaked") }
	if err := os.WriteFile("verification-ran", []byte("GOWORK=off"), 0600); err != nil { panic(err) }
	if _, err := os.Stat("reject-verification"); err == nil { os.Exit(17) }
}
`

func runInstallerFixture(t *testing.T, platform installerPlatform, source, destination, state, choice string, extraEnv ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
	defer cancel()
	arguments := []string{filepath.Join(source, filepath.FromSlash(platform.script)), destination}
	if platform.powershell {
		arguments = []string{"-NoLogo", "-NoProfile", "-NonInteractive"}
		if platform.name == "windows-ps5" {
			arguments = append(arguments, "-ExecutionPolicy", "Bypass")
		}
		arguments = append(arguments, "-File", filepath.Join(source, filepath.FromSlash(platform.script)),
			"-Destination", destination, "-StateDirectory", state, "-Firewall", choice)
	} else {
		for i := range arguments {
			arguments[i] = filepath.ToSlash(arguments[i])
		}
	}
	command := exec.CommandContext(ctx, platform.shell, arguments...)
	command.Dir = source
	command.Env = buildEnvironment(runtime.GOOS, runtime.GOARCH)
	// A source installer must explicitly isolate itself from an ambient workspace.
	command.Env = append(command.Env, "GOWORK="+filepath.Join(source, "nonexistent.work"))
	command.Env = append(command.Env, extraEnv...)
	return command.CombinedOutput()
}

func writeInstallerFixture(t *testing.T, root, path, content string) {
	t.Helper()
	destination := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func assertInstallerFile(t *testing.T, path, expected string) {
	t.Helper()
	actual, err := os.ReadFile(path)
	if err != nil || string(actual) != expected {
		t.Fatalf("%s: got %q, error %v; want %q", path, actual, err, expected)
	}
}
