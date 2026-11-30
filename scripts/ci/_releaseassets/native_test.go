package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeReleaseSelectsStandaloneTargets(t *testing.T) {
	for _, platform := range []struct{ os, arch, target string }{
		{"linux", "amd64", "x86_64-unknown-linux-musl"},
		{"linux", "arm64", "aarch64-unknown-linux-musl"},
	} {
		target, err := nativeReleaseTarget(platform.os, platform.arch)
		if err != nil || target != platform.target {
			t.Fatalf("target for %s/%s = %q, %v", platform.os, platform.arch, target, err)
		}
	}
	for _, unsupported := range []struct{ os, arch string }{
		{"linux", "unsupported"},
		{"windows", "amd64"},
		{"darwin", "arm64"},
	} {
		if _, err := nativeReleaseTarget(unsupported.os, unsupported.arch); err == nil {
			t.Fatalf("unsupported distribution target %s/%s accepted", unsupported.os, unsupported.arch)
		}
	}
	const sampleCommit = "0123456789abcdef0123456789abcdef01234567"
	environment := nativeReleaseEnvironment([]string{
		"PATH=tools", "CARGO_HOME=registry", "RUSTFLAGS=ambient",
		"CARGO_ENCODED_RUSTFLAGS=ambient", "CARGO_BUILD_TARGET=ambient", "CARGO_TARGET_DIR=ambient",
		"WINDSHARE_BUILD_RELEASE=ambient", "WINDSHARE_BUILD_COMMIT=ambient", "WINDSHARE_BUILD_DIRTY=true",
		"WINDSHARE_RESOLVED_BUILD_RELEASE=ambient", "WINDSHARE_RESOLVED_BUILD_COMMIT=ambient", "WINDSHARE_RESOLVED_BUILD_DIRTY=true",
		"CFLAGS=-march=ambient", "TARGET_CFLAGS=-mbmi", "CXXFLAGS_x86_64-unknown-linux-musl=-march=ambient",
	}, linuxAMD64RelayTarget, "v0.1.8", sampleCommit)
	joined := strings.Join(environment, "\n")
	if strings.Contains(joined, "ambient") || !strings.Contains(joined, "PATH=tools") ||
		!strings.Contains(joined, "CARGO_HOME=registry") || !strings.Contains(joined, "+crt-static") ||
		!strings.Contains(joined, "target-cpu=x86-64") ||
		strings.Contains(joined, "-mbmi") || !strings.Contains(joined, "CFLAGS="+linuxBaselineCFlags) ||
		!strings.Contains(joined, "CXXFLAGS="+linuxBaselineCFlags) ||
		!strings.Contains(joined, "WINDSHARE_BUILD_RELEASE=v0.1.8") ||
		!strings.Contains(joined, "WINDSHARE_BUILD_COMMIT="+sampleCommit) ||
		!strings.Contains(joined, "WINDSHARE_BUILD_DIRTY=false") {
		t.Fatalf("release build inherited target or flag overrides: %q", environment)
	}
	if got := expectedNativeRelayVersion("v0.1.8", sampleCommit); got != "wsrelay v0.1.8 ("+sampleCommit+")" {
		t.Fatalf("expectedNativeRelayVersion = %q", got)
	}

	armEnv := strings.Join(nativeReleaseEnvironment([]string{
		"PATH=tools", "CFLAGS_aarch64-unknown-linux-musl=-march=ambient", "RUSTFLAGS=ambient",
		"WINDSHARE_BUILD_RELEASE=ambient", "WINDSHARE_BUILD_COMMIT=ambient", "WINDSHARE_BUILD_DIRTY=true",
	}, linuxARM64RelayTarget, "v0.1.8", sampleCommit), "\n")
	if strings.Contains(armEnv, "ambient") || strings.Contains(armEnv, "target-cpu=x86-64") ||
		!strings.Contains(armEnv, "RUSTFLAGS=-C target-feature=+crt-static") ||
		!strings.Contains(armEnv, "WINDSHARE_BUILD_RELEASE=v0.1.8") ||
		!strings.Contains(armEnv, "WINDSHARE_BUILD_COMMIT="+sampleCommit) ||
		!strings.Contains(armEnv, "WINDSHARE_BUILD_DIRTY=false") {
		t.Fatalf("arm64 release env unexpected: %q", armEnv)
	}
}

func TestNativeReleaseUsesCargoExecutableEvidence(t *testing.T) {
	executable := filepath.Join(t.TempDir(), nativeRelayBinary)
	message, err := json.Marshal(map[string]any{
		"reason": "compiler-artifact", "target": map[string]string{"name": nativeRelayBinary},
		"executable": executable,
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"reason":"build-script-executed"}
{"reason":"compiler-artifact","target":{"name":"dependency"},"executable":null}
` + string(message)
	got, err := nativeReleaseArtifact(strings.NewReader(stream))
	if err != nil || got != executable {
		t.Fatalf("artifact = %q, %v", got, err)
	}
	for _, invalid := range []string{
		"", "invalid JSON",
		`{"reason":"compiler-artifact","target":{"name":"relay-native"},"executable":"relative"}`,
		`{"reason":"build-finished","success":true}`,
	} {
		if _, err := nativeReleaseArtifact(strings.NewReader(invalid)); err == nil {
			t.Fatalf("accepted missing or invalid release artifact: %s", invalid)
		}
	}
}
