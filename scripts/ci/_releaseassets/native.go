package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	linuxAMD64RelayTarget   = "x86_64-unknown-linux-musl"
	linuxARM64RelayTarget   = "aarch64-unknown-linux-musl"
	windowsAMD64RelayTarget = "x86_64-pc-windows-msvc"

	linuxBaselineCFlags     = "-march=x86-64 -mtune=generic"
	nativeRelayPackage      = "windshare-relay-native"
	nativeRelayBinary       = "relay-native"
	nativeRelayProbeTimeout = 5 * time.Second
)

func nativeReleaseTarget(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return linuxAMD64RelayTarget, nil
	case "linux/arm64":
		return linuxARM64RelayTarget, nil
	case "windows/amd64":
		return windowsAMD64RelayTarget, nil
	default:
		return "", fmt.Errorf("unsupported native relay release target %s/%s", goos, goarch)
	}
}

func buildNativeRelay(source, destination string) error {
	target, err := nativeReleaseTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	workspace := filepath.Join(source, "relay-rust")
	// Keep Cargo's target directory outside the nested release checkout so MSVC
	// link.exe stays below Windows MAX_PATH on deep Cargo build-dir paths.
	targetDir, err := os.MkdirTemp("", "ws-r-")
	if err != nil {
		return fmt.Errorf("create native relay target directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(targetDir) }()
	command := exec.Command("rustup", "run", "stable", "cargo", "build",
		"--locked", "--release", "--package", nativeRelayPackage, "--bin", nativeRelayBinary,
		"--target", target, "--target-dir", targetDir,
		"--message-format=json-render-diagnostics")
	command.Dir = workspace
	command.Env = nativeReleaseEnvironment(os.Environ(), target)
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("build native relay for %s: %w", target, err)
	}
	executable, err := nativeReleaseArtifact(&output)
	if err != nil {
		return err
	}
	if err := copyFile(executable, destination); err != nil {
		return err
	}
	if err := os.Chmod(destination, 0o755); err != nil {
		return err
	}
	// Probe the shipped file, so a wrong-target executable cannot survive until
	// a user tries to start the installed server.
	ctx, cancel := context.WithTimeout(context.Background(), nativeRelayProbeTimeout)
	defer cancel()
	if output, err := exec.CommandContext(ctx, destination, "--help").CombinedOutput(); err != nil {
		return fmt.Errorf("probe release relay: %s: %w", output, err)
	}
	return nil
}

func nativeReleaseEnvironment(inherited []string, target string) []string {
	environment := make([]string, 0, len(inherited)+3)
	isMusl := target == linuxAMD64RelayTarget || target == linuxARM64RelayTarget
	for _, item := range inherited {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(strings.ReplaceAll(key, "-", "_")) {
		case "CARGO_BUILD_TARGET", "CARGO_TARGET_DIR", "CARGO_ENCODED_RUSTFLAGS", "RUSTFLAGS":
			continue
		case "CFLAGS", "CXXFLAGS", "TARGET_CFLAGS", "TARGET_CXXFLAGS",
			"CFLAGS_X86_64_UNKNOWN_LINUX_MUSL", "CXXFLAGS_X86_64_UNKNOWN_LINUX_MUSL",
			"CFLAGS_AARCH64_UNKNOWN_LINUX_MUSL", "CXXFLAGS_AARCH64_UNKNOWN_LINUX_MUSL":
			if isMusl {
				continue
			}
		}
		environment = append(environment, item)
	}
	// Release binaries must run without a separately installed C runtime. The
	// explicit Cargo target also keeps this flag off host build scripts.
	if target == linuxAMD64RelayTarget {
		// The distribution compiler can default to x86-64-v3. Bundled SQLite
		// runs before CPU dispatch and must open databases on baseline amd64.
		environment = append(environment, "CFLAGS="+linuxBaselineCFlags, "CXXFLAGS="+linuxBaselineCFlags)
	}
	rustflags := "-C target-feature=+crt-static"
	if target == linuxAMD64RelayTarget || target == windowsAMD64RelayTarget {
		rustflags = "-C target-cpu=x86-64 " + rustflags
	}
	return append(environment, "RUSTFLAGS="+rustflags)
}

func nativeReleaseArtifact(output io.Reader) (string, error) {
	decoder := json.NewDecoder(output)
	for {
		var message struct {
			Reason string `json:"reason"`
			Target struct {
				Name string `json:"name"`
			} `json:"target"`
			Executable string `json:"executable"`
		}
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return "", errors.New("cargo did not produce the release relay executable")
			}
			return "", fmt.Errorf("decode release relay artifact: %w", err)
		}
		if message.Reason != "compiler-artifact" || message.Target.Name != nativeRelayBinary || message.Executable == "" {
			continue
		}
		if !filepath.IsAbs(message.Executable) {
			return "", fmt.Errorf("release relay executable is not absolute: %q", message.Executable)
		}
		return message.Executable, nil
	}
}
