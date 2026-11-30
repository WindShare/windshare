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
	platforms := availableInstallerPlatforms(t)

	for _, platform := range platforms {
		t.Run(platform.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name        string
				tags        []string
				dirty       bool
				nestedInGit bool
				wantRelease string
				wantCommit  bool
				wantDirty   string
			}{
				{
					name:        "clean canonical release tag",
					tags:        []string{"v0.1.8"},
					wantRelease: "v0.1.8",
					wantCommit:  true,
					wantDirty:   "false",
				},
				{
					name:       "clean untagged commit",
					wantCommit: true,
					wantDirty:  "false",
				},
				{
					name:       "dirty tagged checkout clears release",
					tags:       []string{"v0.1.8"},
					dirty:      true,
					wantCommit: true,
					wantDirty:  "true",
				},
				{
					name:       "prerelease and overflow tags are ignored",
					tags:       []string{"v0.1.8-rc.1", "v01.2.3", "v18446744073709551616.0.0"},
					wantCommit: true,
					wantDirty:  "false",
				},
				{
					name:       "multiple canonical tags stay revision-only",
					tags:       []string{"v0.1.8", "v0.1.9"},
					wantCommit: true,
					wantDirty:  "false",
				},
				{
					name:        "extracted source inside enclosing git repo stays unstamped",
					tags:        []string{"v0.1.8"},
					nestedInGit: true,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()
					gitRoot := filepath.Join(root, "repo with spaces")
					source := gitRoot
					if tc.nestedInGit {
						source = filepath.Join(gitRoot, "extracted source")
					}
					destination := filepath.Join(root, "installed app")
					state := filepath.Join(root, "private setup state")

					for _, path := range []string{platform.script, "scripts/install/windows/network.psm1"} {
						content, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(path)))
						if err != nil {
							t.Fatal(err)
						}
						writeInstallerFixture(t, source, path, string(content))
					}
					writeInstallerFixture(t, source, "go.mod", "module github.com/windshare/windshare\n\ngo 1.23\n")
					writeInstallerFixture(t, source, "scripts/ci/_piondeps/main.go", installerCleanVerifierFixture)
					writeInstallerFixture(t, source, "internal/buildinfo/buildinfo.go", installerBuildInfoFixture)
					writeInstallerFixture(t, source, "cmd/wind/main.go", installerWindStampFixture)

					if tc.nestedInGit {
						writeInstallerFixture(t, gitRoot, "outer.txt", "enclosing repository\n")
					}
					runInstallerGit(t, gitRoot, "init", "--quiet")
					if tc.nestedInGit {
						runInstallerGit(t, gitRoot, "add", "outer.txt")
					} else {
						runInstallerGit(t, gitRoot, "add", ".")
					}
					runInstallerGit(t, gitRoot, "-c", "user.name=WindShare", "-c", "user.email=test@windshare.invalid", "commit", "--quiet", "-m", "fixture")
					headSHA := strings.TrimSpace(runInstallerGit(t, gitRoot, "rev-parse", "HEAD"))
					for _, tag := range tc.tags {
						runInstallerGit(t, gitRoot, "tag", tag)
					}
					if tc.dirty {
						writeInstallerFixture(t, source, "dirty.txt", "uncommitted\n")
					}

					var extraEnv []string
					if tc.nestedInGit {
						// Verify ambient GIT_* redirects cannot make an extracted source bundle
						// inherit an enclosing repository's commit or release tag.
						extraEnv = []string{
							"GIT_DIR=" + filepath.Join(gitRoot, ".git"),
							"GIT_WORK_TREE=" + gitRoot,
						}
					} else {
						extraEnv = []string{
							"GIT_DIR=" + filepath.Join(root, "redirected.git"),
							"GIT_WORK_TREE=" + filepath.Join(root, "redirected-worktree"),
						}
					}
					output, err := runInstallerFixture(t, platform, source, destination, state, "Skip", extraEnv...)
					if err != nil {
						t.Fatalf("install failed: %v\n%s", err, output)
					}
					installed := filepath.Join(destination, platform.binary)
					command := exec.Command(installed)
					if platform.name == "posix" {
						command = exec.Command(platform.shell, "-c", `exec "$1"`, "installer-fixture", filepath.ToSlash(installed))
					}
					gotBytes, err := command.CombinedOutput()
					if err != nil {
						t.Fatalf("run installed binary: %v\n%s", err, gotBytes)
					}
					wantCommit := ""
					if tc.wantCommit {
						wantCommit = headSHA
					}
					want := "release=" + tc.wantRelease + "|commit=" + wantCommit + "|dirty=" + tc.wantDirty
					if got := strings.TrimSpace(string(gotBytes)); got != want {
						t.Fatalf("stamped build = %q, want %q", got, want)
					}
				})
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
		platforms = append(platforms, installerPlatform{"windows", shell, "scripts/install/windows/install.ps1", "wind.exe"})
	}
	bash, err := exec.LookPath("bash")
	if runtime.GOOS == "windows" {
		bash = filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe")
		_, err = os.Stat(bash)
	}
	if err == nil {
		platforms = append(platforms, installerPlatform{"posix", bash, "scripts/install/install.sh", "wind"})
	} else if runtime.GOOS != "windows" {
		t.Fatal("POSIX installer regression requires bash:", err)
	} else {
		t.Log("POSIX cross-platform regression unavailable on this Windows host:", err)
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

const installerBuildInfoFixture = `package buildinfo
var (
	release string
	commit  string
	dirty   string
)
func Summary() string { return "release=" + release + "|commit=" + commit + "|dirty=" + dirty }
`

const installerWindStampFixture = `package main
import (
	"fmt"
	"github.com/windshare/windshare/internal/buildinfo"
)
func main() { fmt.Println(buildinfo.Summary()) }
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
	if platform.name == "windows" {
		arguments = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-File", arguments[0],
			"-Destination", destination, "-StateDirectory", state, "-Firewall", choice}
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
