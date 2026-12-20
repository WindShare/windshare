package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

func signedTestNetworkConfig(t *testing.T, frontendURL string, mirrorFetch func(*http.Request) ([]byte, error)) *networkconfig.Config {
	t.Helper()
	now := time.Now().UTC()
	root := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	online := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, 32))
	roots := []nodedirectory.Root{{ID: "root", Key: root.Public().(ed25519.PublicKey)}}
	cert, err := nodedirectory.Certify(nodedirectory.Certificate{
		Format:     1,
		Network:    "test",
		Generation: 1,
		Key:        base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
		NotBefore:  now.Add(-time.Hour),
		ExpiresAt:  now.Add(30 * 24 * time.Hour),
	}, "root", root)
	if err != nil {
		t.Fatal(err)
	}
	payload := nodedirectory.Payload{
		Format:     1,
		Network:    "test",
		Generation: 1,
		Serial:     1,
		IssuedAt:   now.Add(-time.Minute),
		ExpiresAt:  now.Add(24 * time.Hour),
		Nodes: []nodedirectory.Node{{
			Alias:        "jp1",
			NodeKey:      base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
			Relay:        "https://jp1.example",
			Roles:        []string{"relay"},
			Zone:         "global",
			Region:       "jp",
			Provider:     "provider",
			Operator:     "operator",
			CapacityMbps: 50,
			Status:       nodedirectory.Active,
		}},
	}
	embedded, err := nodedirectory.Sign(payload, cert, online, roots)
	if err != nil {
		t.Fatal(err)
	}
	return &networkconfig.Config{
		LinkHost:       frontendURL,
		BackupEntry:    frontendURL,
		BootstrapNodes: []string{"https://bootstrap.invalid"},
		Directory: networkdirectory.Config{
			Network:         "test",
			Roots:           roots,
			Embedded:        embedded,
			Mirrors:         []string{"https://mirror.invalid/directory"},
			FallbackMirrors: []string{"https://fallback.invalid/directory"},
			Fetch:           mirrorFetch,
		},
	}
}

func TestShareConfiguredRelaysOnlySkipsUnsolicitedNetworkProbes(t *testing.T) {
	var frontendHits, mirrorHits atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontendHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()

	dir := t.TempDir()
	sharedPath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sharedPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseNetwork := signedTestNetworkConfig(t, frontend.URL, func(*http.Request) ([]byte, error) {
		mirrorHits.Add(1)
		return nil, errors.New("unexpected mirror fetch")
	})

	app := &App{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		loadNetwork: func() (*networkconfig.Config, error) {
			return baseNetwork, nil
		},
		engineConfig: engine.Config{
			Share: engine.ShareDependencies{
				Relays: func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) {
					return nil, errors.New("stop after startup")
				},
			},
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	_ = app.Run(t.Context(), []string{
		"share", sharedPath,
		"--configured-relays-only",
		"--relay", "ws://127.0.0.1:18080/v2/ws",
		"--front-url", "http://127.0.0.1:18080",
	})

	if mirrorHits.Load() != 0 {
		t.Fatalf("directory mirror fetches = %d, want 0", mirrorHits.Load())
	}
	if frontendHits.Load() != 0 {
		t.Fatalf("frontend HEAD probes = %d, want 0", frontendHits.Load())
	}
	// Scoping must not mutate the cached base network config.
	if len(baseNetwork.Directory.Mirrors) != 1 || baseNetwork.LinkHost != frontend.URL || len(baseNetwork.BootstrapNodes) != 1 {
		t.Fatalf("base network config was mutated: %+v", baseNetwork)
	}
}

func TestGetDirectRelaySkipsUnsolicitedNetworkProbes(t *testing.T) {
	var frontendHits, mirrorHits atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontendHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()

	baseNetwork := signedTestNetworkConfig(t, frontend.URL, func(*http.Request) ([]byte, error) {
		mirrorHits.Add(1)
		return nil, errors.New("unexpected mirror fetch")
	})

	senderKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{2}, 16),
		senderKey.Public().(ed25519.PublicKey),
		[]string{"ws://127.0.0.1:18080/v2/ws"},
	)
	if err != nil {
		t.Fatal(err)
	}
	rawLink, err := capability.URL("http://127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}

	app := &App{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		loadNetwork: func() (*networkconfig.Config, error) {
			return baseNetwork, nil
		},
		receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			return nil, errors.New("stop dial")
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	_ = app.Run(t.Context(), []string{"get", "-o", t.TempDir(), "--wait", "10ms", rawLink})

	if mirrorHits.Load() != 0 {
		t.Fatalf("directory mirror fetches = %d, want 0", mirrorHits.Load())
	}
	if frontendHits.Load() != 0 {
		t.Fatalf("frontend HEAD probes = %d, want 0", frontendHits.Load())
	}
}

func TestReceiveNetworkScopePreservesAliasDirectoryAndSkipsFrontends(t *testing.T) {
	aliasScope := receiveNetworkScope(receiveRequest{
		link:         link.Link{NodeAliases: []string{"jp1"}},
		connectivity: engine.ConnectivityAuto,
	})
	if !aliasScope.disableFrontends || aliasScope.disableDirectory || aliasScope.disableCommunity {
		t.Fatalf("alias auto scope = %+v, want disableFrontends=true only", aliasScope)
	}

	aliasRelayOnly := receiveNetworkScope(receiveRequest{
		link:         link.Link{NodeAliases: []string{"jp1"}},
		connectivity: engine.ConnectivityRelayOnly,
	})
	if !aliasRelayOnly.disableFrontends || aliasRelayOnly.disableDirectory || !aliasRelayOnly.disableCommunity {
		t.Fatalf("alias relay-only scope = %+v, want disableFrontends+disableCommunity", aliasRelayOnly)
	}

	directScope := receiveNetworkScope(receiveRequest{
		link:         link.Link{Relays: []string{"ws://127.0.0.1:18080/v2/ws"}},
		connectivity: engine.ConnectivityAuto,
	})
	if !directScope.disableFrontends || !directScope.disableDirectory || !directScope.disableCommunity {
		t.Fatalf("direct scope = %+v, want all background probes disabled", directScope)
	}
}

func TestLocalCommandsSkipBuiltinNetworkLoad(t *testing.T) {
	t.Run("resume list", func(t *testing.T) {
		loaded := false
		app := &App{
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
			Stdin:  strings.NewReader(""),
			loadNetwork: func() (*networkconfig.Config, error) {
				loaded = true
				return nil, errors.New("unexpected network load")
			},
		}
		t.Cleanup(app.closeTerminalOutput)
		code := app.Run(t.Context(), []string{"resume", "list", "-o", t.TempDir()})
		if code != ExitOK {
			t.Fatalf("resume list exit=%d stderr=%q", code, app.Stderr.(*bytes.Buffer).String())
		}
		if loaded {
			t.Fatal("resume list unexpectedly loaded built-in network")
		}
	})

	t.Run("relay cancel", func(t *testing.T) {
		loaded := false
		app := &App{
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
			Stdin:  strings.NewReader(""),
			loadNetwork: func() (*networkconfig.Config, error) {
				loaded = true
				return nil, errors.New("unexpected network load")
			},
		}
		t.Cleanup(app.closeTerminalOutput)
		_ = app.Run(t.Context(), []string{"relay", "cancel", "https://relay.example"})
		if loaded {
			t.Fatal("relay cancel unexpectedly loaded built-in network")
		}
	})
}
