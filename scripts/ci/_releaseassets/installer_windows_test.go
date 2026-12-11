package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsInstallerShortTemporaryPath(t *testing.T) {
	root := t.TempDir()
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	size, err := windows.GetShortPathName(path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, size)
	if _, err := windows.GetShortPathName(path, &buffer[0], size); err != nil {
		t.Fatal(err)
	}
	shortRoot := windows.UTF16ToString(buffer)
	if strings.EqualFold(shortRoot, root) {
		t.Skip("temporary volume does not provide an 8.3 alias")
	}
	shell, err := exec.LookPath("pwsh")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	// A binary fixture reproduces the runner's aliases without another Go build.
	platform := installerPlatform{
		name: "windows", shell: shell, script: "scripts/install/windows/install.ps1", binary: "wind.exe", powershell: true,
	}
	testInstallerFixture(t, repository, platform, "binary-bundle", shortRoot)
}

func TestWindowsInstallerRefusesDesktopManagedDirectory(t *testing.T) {
	repository, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	var platforms []installerPlatform
	for _, platform := range stampingInstallerPlatforms(t) {
		if platform.powershell {
			platforms = append(platforms, platform)
		}
	}
	if len(platforms) == 0 {
		t.Fatal("expected at least one Windows PowerShell runtime")
	}

	for _, platform := range platforms {
		t.Run(platform.name, func(t *testing.T) {
			root := t.TempDir()
			source := filepath.Join(root, "binary bundle")
			destination := filepath.Join(root, "WindShare")
			alternate := filepath.Join(root, "Standalone CLI")
			state := filepath.Join(root, "state")

			for _, path := range []string{platform.script, "scripts/install/windows/network.psm1"} {
				content, err := os.ReadFile(filepath.Join(repository, filepath.FromSlash(path)))
				if err != nil {
					t.Fatal(err)
				}
				writeInstallerFixture(t, source, path, string(content))
			}
			writeInstallerFixture(t, source, "wind.exe", "STANDALONE_BUNDLE_WIND")
			writeInstallerFixture(t, destination, "windshare.exe", "DESKTOP_EXECUTABLE")
			writeInstallerFixture(t, destination, "wind.exe", "DESKTOP_BUNDLED_WIND")
			writeInstallerFixture(t, state, "network-preference.json", `{"schema":2,"choice":"skip"}`)

			installOut, installErr := runInstallerFixture(t, platform, source, destination, state, "Skip")
			if installErr == nil {
				t.Fatalf("install unexpectedly overwrote desktop-managed directory:\n%s", installOut)
			}
			if !strings.Contains(string(installOut), "WindShare Desktop manages") || !strings.Contains(string(installOut), "-Destination") {
				t.Fatalf("unexpected install refusal message:\n%s", installOut)
			}
			assertInstallerFile(t, filepath.Join(destination, "wind.exe"), "DESKTOP_BUNDLED_WIND")
			assertInstallerFile(t, filepath.Join(state, "network-preference.json"), `{"schema":2,"choice":"skip"}`)

			ctx, cancel := context.WithTimeout(context.Background(), installerTimeout)
			defer cancel()
			uninstallArgs := []string{"-NoLogo", "-NoProfile", "-NonInteractive"}
			if platform.name == "windows-ps5" {
				uninstallArgs = append(uninstallArgs, "-ExecutionPolicy", "Bypass")
			}
			uninstallArgs = append(uninstallArgs, "-File", filepath.Join(source, filepath.FromSlash(platform.script)),
				"-Destination", destination, "-StateDirectory", state, "-Uninstall")
			uninstallCmd := exec.CommandContext(ctx, platform.shell, uninstallArgs...)
			uninstallCmd.Dir = source
			uninstallCmd.Env = buildEnvironment(runtime.GOOS, runtime.GOARCH)
			uninstallOut, uninstallErr := uninstallCmd.CombinedOutput()
			if uninstallErr == nil {
				t.Fatalf("uninstall unexpectedly modified desktop-managed directory:\n%s", uninstallOut)
			}
			if !strings.Contains(string(uninstallOut), "WindShare Desktop manages") || !strings.Contains(string(uninstallOut), "Installed apps") {
				t.Fatalf("unexpected uninstall refusal message:\n%s", uninstallOut)
			}
			assertInstallerFile(t, filepath.Join(destination, "wind.exe"), "DESKTOP_BUNDLED_WIND")
			assertInstallerFile(t, filepath.Join(destination, "windshare.exe"), "DESKTOP_EXECUTABLE")
			assertInstallerFile(t, filepath.Join(state, "network-preference.json"), `{"schema":2,"choice":"skip"}`)

			// Installing into a separate directory without windshare.exe remains unaffected.
			altOut, altErr := runInstallerFixture(t, platform, source, alternate, state, "Skip")
			if altErr != nil {
				t.Fatalf("alternate destination install failed: %v\n%s", altErr, altOut)
			}
			assertInstallerFile(t, filepath.Join(alternate, "wind.exe"), "STANDALONE_BUNDLE_WIND")
		})
	}
}
