package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/supershare"
	"github.com/windshare/windshare/host/desktop"
)

var _ desktop.RedemptionService = (*supershare.Client)(nil)

func TestABIValuesAndHostOwnership(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("WINDSHARE_CONFIG_FILE", filepath.Join(t.TempDir(), "config.json"))
	previous := loadNetwork
	t.Cleanup(func() { loadNetwork = previous })
	loadNetwork = func() (*networkconfig.Config, error) { return nil, nil }

	started := startHost()
	if started.Error != "" || started.Handle == 0 || started.Endpoint == nil {
		t.Fatalf("%+v", started)
	}
	if startHost().Error == "" {
		t.Fatal("created a second application engine")
	}
	if result := stopHost(started.Handle + 1); result.Error == "" || result.Released {
		t.Fatal("foreign handle accepted")
	}
	if result := stopHost(started.Handle); result.Error != "" || !result.Released {
		t.Fatalf("host stop = %+v", result)
	}
	if stopHost(started.Handle).Error == "" {
		t.Fatal("retired handle accepted")
	}
	value := WindShareHostStart()
	if value == nil {
		t.Fatal("missing C-owned result")
	}
	WindShareHostFree(value)
	value = WindShareHostStop(0)
	WindShareHostFree(value)
	if result := stopHost(registry.handle); result.Error != "" {
		t.Fatal(result.Error)
	}

	loadNetwork = func() (*networkconfig.Config, error) { return nil, errors.New("network load failed") }
	if failed := startHost(); failed.Error != "network load failed" || failed.Handle != 0 || failed.Endpoint != nil {
		t.Fatalf("network load failure = %+v", failed)
	}
}

func TestStartHostValidatesCompiledSuperShareOrigin(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("WINDSHARE_CONFIG_FILE", filepath.Join(t.TempDir(), "config.json"))
	previousNetwork := loadNetwork
	previousOrigin := superShareOrigin
	t.Cleanup(func() {
		loadNetwork = previousNetwork
		superShareOrigin = previousOrigin
	})
	loadNetwork = func() (*networkconfig.Config, error) { return nil, nil }

	// Keep startup fail-fast for invalid compiled-in origins so packaging checks
	// reject misbuilt binaries even when callers bypass Cargo's build script.
	superShareOrigin = "https://donate.ourworld.top/v1/supershare/redeem"
	if failed := startHost(); failed.Error == "" || failed.Handle != 0 || failed.Endpoint != nil {
		t.Fatalf("invalid compiled origin = %+v", failed)
	}

	superShareOrigin = ""
	disabled := startHost()
	if disabled.Error != "" || disabled.Handle == 0 || disabled.Endpoint == nil {
		t.Fatalf("empty origin should disable redemption cleanly: %+v", disabled)
	}
	if stopped := stopHost(disabled.Handle); stopped.Error != "" {
		t.Fatal(stopped.Error)
	}
}

func TestDefaultBuiltInNetworkLoadsReleaseManifest(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("WINDSHARE_CONFIG_FILE", configPath)
	network, err := defaultBuiltInNetwork()
	if err != nil {
		t.Fatal(err)
	}
	if network == nil || network.CommunitySettingsPath != configPath || network.Directory.Network == "" || network.Directory.Cache == nil {
		t.Fatalf("built-in network config = %+v", network)
	}

	// Empty WINDSHARE_CONFIG_FILE stays non-fatal at host startup so the desktop
	// app can launch and render structured settings repair guidance, while
	// preventing account operations from falling back to an in-memory store.
	t.Setenv("WINDSHARE_CONFIG_FILE", "")
	emptyNetwork, err := defaultBuiltInNetwork()
	if err != nil {
		t.Fatalf("empty env broke host startup: %v", err)
	}
	if emptyNetwork == nil || emptyNetwork.CommunitySettingsPath != "" {
		t.Fatalf("empty env network config = %+v", emptyNetwork)
	}
	if emptyNetwork.Authority != nil {
		if emptyNetwork.Authority.Store == nil {
			t.Fatal("empty env left account store nil (would fall back to MemoryStore)")
		}
		if _, err := emptyNetwork.Authority.Store.Load(context.Background()); !errors.Is(err, account.ErrInvalidState) || !errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
			t.Fatalf("empty env account store Load() = %v, want ErrInvalidState + ErrEmptyConfigFileEnv", err)
		}
	}
}
