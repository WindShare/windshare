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

func signedTestNetworkConfig(t *testing.T, frontendURL string, bootstrapURL string, mirrorFetch func(*http.Request) ([]byte, error)) *networkconfig.Config {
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
	if bootstrapURL == "" {
		bootstrapURL = "https://bootstrap.invalid"
	}
	return &networkconfig.Config{
		LinkHost:       frontendURL,
		BackupEntry:    frontendURL,
		BootstrapNodes: []string{bootstrapURL},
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
	var frontendHits, mirrorHits, communityHits atomic.Int32
	var loadNetworkCalls, relaysCalls atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontendHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()
	bootstrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		communityHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer bootstrap.Close()

	dir := t.TempDir()
	sharedPath := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sharedPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, func(*http.Request) ([]byte, error) {
		mirrorHits.Add(1)
		return nil, errors.New("unexpected mirror fetch")
	})

	app := &App{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		loadNetwork: func() (*networkconfig.Config, error) {
			loadNetworkCalls.Add(1)
			return baseNetwork, nil
		},
		engineConfig: engine.Config{
			Share: engine.ShareDependencies{
				Relays: func(context.Context, []relayprofile.Registration) (engine.ShareRelays, error) {
					relaysCalls.Add(1)
					return nil, errors.New("stop after startup")
				},
			},
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	code := app.Run(t.Context(), []string{
		"share", sharedPath,
		"--configured-relays-only",
		"--relay", "ws://127.0.0.1:18080/v2/ws",
		"--front-url", "http://127.0.0.1:18080",
	})
	if code == ExitUsage {
		t.Fatalf("share exited with ExitUsage: stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if loadNetworkCalls.Load() != 1 {
		t.Fatalf("loadNetwork calls = %d, want 1", loadNetworkCalls.Load())
	}
	if relaysCalls.Load() == 0 {
		t.Fatalf("Share.Relays was not called; stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if mirrorHits.Load() != 0 {
		t.Fatalf("directory mirror fetches = %d, want 0", mirrorHits.Load())
	}
	if frontendHits.Load() != 0 {
		t.Fatalf("frontend HEAD probes = %d, want 0", frontendHits.Load())
	}
	if communityHits.Load() != 0 {
		t.Fatalf("community bootstrap pulls = %d, want 0", communityHits.Load())
	}
	// Scoping must not mutate the cached base network config.
	if len(baseNetwork.Directory.Mirrors) != 1 || baseNetwork.LinkHost != frontend.URL || len(baseNetwork.BootstrapNodes) != 1 {
		t.Fatalf("base network config was mutated: %+v", baseNetwork)
	}
}

func TestGetDirectRelaySkipsUnsolicitedNetworkProbes(t *testing.T) {
	var frontendHits, mirrorHits, communityHits atomic.Int32
	var loadNetworkCalls, dialCalls atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontendHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()
	bootstrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		communityHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer bootstrap.Close()

	baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, func(*http.Request) ([]byte, error) {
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
			loadNetworkCalls.Add(1)
			return baseNetwork, nil
		},
		receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			dialCalls.Add(1)
			return nil, errors.New("stop dial")
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	code := app.Run(t.Context(), []string{"get", "-o", t.TempDir(), "--wait-timeout", "10ms", rawLink})
	if code == ExitUsage {
		t.Fatalf("get exited with ExitUsage: stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if loadNetworkCalls.Load() != 1 {
		t.Fatalf("loadNetwork calls = %d, want 1", loadNetworkCalls.Load())
	}
	if dialCalls.Load() == 0 {
		t.Fatalf("receiverDial was not called; stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if mirrorHits.Load() != 0 {
		t.Fatalf("directory mirror fetches = %d, want 0", mirrorHits.Load())
	}
	if frontendHits.Load() != 0 {
		t.Fatalf("frontend HEAD probes = %d, want 0", frontendHits.Load())
	}
	if communityHits.Load() != 0 {
		t.Fatalf("community bootstrap pulls = %d, want 0", communityHits.Load())
	}
}

func TestGetAliasLinkSkipsFrontendsAndCommunityProbes(t *testing.T) {
	var frontendHits, communityHits atomic.Int32
	var loadNetworkCalls, dialCalls atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontendHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()
	bootstrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		communityHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer bootstrap.Close()

	baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, func(*http.Request) ([]byte, error) {
		return nil, errors.New("offline mirror")
	})

	senderKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{10}, 32))
	capability, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{3}, 16),
		senderKey.Public().(ed25519.PublicKey),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	capability.NodeAliases = []string{"jp1"}
	rawLink, err := capability.URL("http://127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}

	app := &App{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		loadNetwork: func() (*networkconfig.Config, error) {
			loadNetworkCalls.Add(1)
			return baseNetwork, nil
		},
		receiverDial: func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			dialCalls.Add(1)
			return nil, errors.New("stop dial")
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	code := app.Run(t.Context(), []string{"get", "-o", t.TempDir(), "--wait-timeout", "10ms", rawLink})
	if code == ExitUsage {
		t.Fatalf("get exited with ExitUsage: stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if loadNetworkCalls.Load() != 1 {
		t.Fatalf("loadNetwork calls = %d, want 1", loadNetworkCalls.Load())
	}
	if dialCalls.Load() == 0 {
		t.Fatalf("receiverDial was not called; stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if frontendHits.Load() != 0 {
		t.Fatalf("frontend HEAD probes = %d, want 0", frontendHits.Load())
	}
	if communityHits.Load() != 0 {
		t.Fatalf("community bootstrap pulls = %d, want 0", communityHits.Load())
	}
}

func TestReceiveNetworkScopePreservesAliasDirectoryAndSkipsFrontends(t *testing.T) {
	aliasScope := receiveNetworkScope(receiveRequest{
		link:         link.Link{NodeAliases: []string{"jp1"}},
		connectivity: engine.ConnectivityAuto,
	})
	if !aliasScope.disableFrontends || aliasScope.disableDirectory || !aliasScope.disableCommunity {
		t.Fatalf("alias auto scope = %+v, want disableFrontends+disableCommunity with directory enabled", aliasScope)
	}

	aliasRelayOnly := receiveNetworkScope(receiveRequest{
		link:         link.Link{NodeAliases: []string{"jp1"}},
		connectivity: engine.ConnectivityRelayOnly,
	})
	if !aliasRelayOnly.disableFrontends || aliasRelayOnly.disableDirectory || !aliasRelayOnly.disableCommunity {
		t.Fatalf("alias relay-only scope = %+v, want disableFrontends+disableCommunity with directory enabled", aliasRelayOnly)
	}

	directScope := receiveNetworkScope(receiveRequest{
		link:         link.Link{Relays: []string{"ws://127.0.0.1:18080/v2/ws"}},
		connectivity: engine.ConnectivityAuto,
	})
	if !directScope.disableFrontends || !directScope.disableDirectory || !directScope.disableCommunity {
		t.Fatalf("direct scope = %+v, want all background probes disabled", directScope)
	}
}

func TestShareNetworkScope(t *testing.T) {
	candidate := relayprofile.Candidate{PublicURL: "ws://127.0.0.1:18080/v2/ws"}
	cases := []struct {
		name string
		req  shareRequest
		want applicationNetworkScope
	}{
		{
			name: "planned keeps full network",
			req:  shareRequest{relayIntent: relayprofile.Plan([]relayprofile.Candidate{candidate})},
			want: applicationNetworkScope{},
		},
		{
			name: "explicit without front-url keeps frontends",
			req:  shareRequest{relayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{candidate})},
			want: applicationNetworkScope{disableDirectory: true, disableCommunity: true},
		},
		{
			name: "explicit with front-url disables all background probes",
			req: shareRequest{
				relayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{candidate}),
				link:        shareLinkPresentation{frontURL: "http://127.0.0.1:18080"},
			},
			want: applicationNetworkScope{disableDirectory: true, disableCommunity: true, disableFrontends: true},
		},
		{
			name: "configured-only without front-url keeps frontends",
			req:  shareRequest{relayIntent: relayprofile.OnlyConfigured([]relayprofile.Candidate{candidate})},
			want: applicationNetworkScope{disableDirectory: true, disableCommunity: true},
		},
		{
			name: "configured-only with front-url disables all background probes",
			req: shareRequest{
				relayIntent: relayprofile.OnlyConfigured([]relayprofile.Candidate{candidate}),
				link:        shareLinkPresentation{frontURL: "http://127.0.0.1:18080"},
			},
			want: applicationNetworkScope{disableDirectory: true, disableCommunity: true, disableFrontends: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shareNetworkScope(tc.req); got != tc.want {
				t.Fatalf("shareNetworkScope() = %+v, want %+v", got, tc.want)
			}
		})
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
