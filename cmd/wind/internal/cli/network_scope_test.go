package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func signedTestNetworkConfig(t *testing.T, frontendURL, bootstrapURL string, snapshotAge time.Duration, mirrorFetch func(*http.Request) ([]byte, error)) *networkconfig.Config {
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
		NotBefore:  now.Add(-snapshotAge - time.Hour),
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
		IssuedAt:   now.Add(-snapshotAge - time.Minute),
		ExpiresAt:  now.Add(-snapshotAge + 24*time.Hour),
		Nodes: []nodedirectory.Node{{
			Alias:        "jp1",
			NodeKey:      base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
			Relay:        "https://jp1.example",
			STUN:         []string{"stun:jp1.example:3478"},
			Roles:        []string{"relay", "stun"},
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
	var authRoot [32]byte
	copy(authRoot[:], root.Public().(ed25519.PublicKey))
	return &networkconfig.Config{
		LinkHost:       frontendURL,
		BackupEntry:    frontendURL,
		BootstrapNodes: []string{bootstrapURL},
		Authority:      &account.Config{URL: "https://api.invalid", Root: authRoot, Store: &account.MemoryStore{}},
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

func TestApplyNetworkPolicyPreservesIdentityAndNarrowsMonotonically(t *testing.T) {
	base := signedTestNetworkConfig(t, "https://front.example", "https://seed.example", 0, nil)
	base.CommunitySettingsPath = "/tmp/config.json"

	policy := networkPolicy{
		directoryRefresh:   networkdirectory.RefreshManual,
		skipFrontendProbes: true,
		disableCommunity:   true,
	}
	scoped := applyNetworkPolicy(base, policy)
	if scoped == base {
		t.Fatal("applyNetworkPolicy did not clone non-zero policy")
	}
	if scoped.Directory.RefreshMode != networkdirectory.RefreshManual ||
		!scoped.SkipFrontendProbes || !scoped.DisableCommunity {
		t.Fatalf("scoped policy = (refresh=%v, skipFrontend=%t, disableCommunity=%t), want (%v, true, true)",
			scoped.Directory.RefreshMode, scoped.SkipFrontendProbes, scoped.DisableCommunity, policy.directoryRefresh)
	}
	// Trust and identity fields must remain intact rather than being erased.
	if scoped.LinkHost != base.LinkHost || scoped.BackupEntry != base.BackupEntry ||
		len(scoped.Directory.Mirrors) != 1 || len(scoped.Directory.FallbackMirrors) != 1 ||
		scoped.CommunitySettingsPath != base.CommunitySettingsPath || len(scoped.BootstrapNodes) != 1 ||
		scoped.Authority != base.Authority {
		t.Fatalf("applyNetworkPolicy unexpectedly wiped identity/trust fields: %+v", scoped)
	}
	if base.Directory.RefreshMode != networkdirectory.RefreshPeriodic || base.SkipFrontendProbes || base.DisableCommunity {
		t.Fatalf("base network config was mutated: %+v", base)
	}

	// Narrowing one field must never re-enable behavior already disabled on base.
	base.Directory.RefreshMode = networkdirectory.RefreshManual
	base.DisableCommunity = true
	narrowed := applyNetworkPolicy(base, networkPolicy{skipFrontendProbes: true})
	if narrowed.Directory.RefreshMode != networkdirectory.RefreshManual ||
		!narrowed.DisableCommunity || !narrowed.SkipFrontendProbes {
		t.Fatalf("applyNetworkPolicy widened base restrictions: %+v", narrowed)
	}

	// RefreshWhenExpired must never relax a base that is already RefreshManual.
	stillManual := applyNetworkPolicy(base, networkPolicy{directoryRefresh: networkdirectory.RefreshWhenExpired})
	if stillManual.Directory.RefreshMode != networkdirectory.RefreshManual || !stillManual.DisableCommunity {
		t.Fatalf("applyNetworkPolicy relaxed RefreshManual to %v: %+v", stillManual.Directory.RefreshMode, stillManual)
	}

	// RefreshWhenExpired on base is preserved against RefreshPeriodic and narrows to RefreshManual.
	base.Directory.RefreshMode = networkdirectory.RefreshWhenExpired
	keptWhenExpired := applyNetworkPolicy(base, networkPolicy{
		directoryRefresh:   networkdirectory.RefreshPeriodic,
		skipFrontendProbes: true,
	})
	if keptWhenExpired.Directory.RefreshMode != networkdirectory.RefreshWhenExpired || !keptWhenExpired.SkipFrontendProbes {
		t.Fatalf("applyNetworkPolicy relaxed RefreshWhenExpired to %v: %+v", keptWhenExpired.Directory.RefreshMode, keptWhenExpired)
	}
	toManual := applyNetworkPolicy(base, networkPolicy{directoryRefresh: networkdirectory.RefreshManual})
	if toManual.Directory.RefreshMode != networkdirectory.RefreshManual {
		t.Fatalf("applyNetworkPolicy did not narrow RefreshWhenExpired to RefreshManual: %+v", toManual)
	}
}

func TestShareConfiguredRelaysOnlyNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		snapshotAge       time.Duration
		wantMirrorRefresh bool
	}{
		{name: "fresh embedded snapshot stays silent", snapshotAge: 0, wantMirrorRefresh: false},
		{name: "grace-window embedded snapshot refreshes directory", snapshotAge: 48 * time.Hour, wantMirrorRefresh: true},
		{name: "expired embedded snapshot refreshes directory", snapshotAge: 10 * 24 * time.Hour, wantMirrorRefresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frontendHits, mirrorHits, communityHits atomic.Int32
			var loadNetworkCalls, relaysCalls atomic.Int32
			mirrorFetched := make(chan struct{})
			var markFetched sync.Once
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
			baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, tc.snapshotAge, func(*http.Request) ([]byte, error) {
				mirrorHits.Add(1)
				markFetched.Do(func() { close(mirrorFetched) })
				return nil, errors.New("offline mirror")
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
						Relays: func(ctx context.Context, _ []relayprofile.Registration) (engine.ShareRelays, error) {
							relaysCalls.Add(1)
							if tc.wantMirrorRefresh {
								select {
								case <-mirrorFetched:
								case <-ctx.Done():
								case <-time.After(5 * time.Second):
									t.Error("timed out waiting for expired directory refresh")
								}
							}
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
			if loadNetworkCalls.Load() != 1 || relaysCalls.Load() == 0 {
				t.Fatalf("loadNetwork=%d relays=%d stderr=%q", loadNetworkCalls.Load(), relaysCalls.Load(), app.Stderr.(*bytes.Buffer).String())
			}
			if (mirrorHits.Load() > 0) != tc.wantMirrorRefresh {
				t.Fatalf("mirrorHits=%d, wantRefresh=%t", mirrorHits.Load(), tc.wantMirrorRefresh)
			}
			if frontendHits.Load() != 0 || communityHits.Load() != 0 {
				t.Fatalf("unexpected probes: frontends=%d community=%d", frontendHits.Load(), communityHits.Load())
			}
		})
	}
}

func TestGetDirectRelayNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		connectivity      string
		snapshotAge       time.Duration
		wantMirrorRefresh bool
	}{
		{name: "auto fresh snapshot stays silent", connectivity: "auto", snapshotAge: 0, wantMirrorRefresh: false},
		{name: "auto grace-window snapshot refreshes directory", connectivity: "auto", snapshotAge: 48 * time.Hour, wantMirrorRefresh: true},
		{name: "auto expired snapshot refreshes directory", connectivity: "auto", snapshotAge: 10 * 24 * time.Hour, wantMirrorRefresh: true},
		{name: "p2p-only expired snapshot refreshes directory", connectivity: "p2p-only", snapshotAge: 10 * 24 * time.Hour, wantMirrorRefresh: true},
		{name: "relay-only expired snapshot stays silent", connectivity: "relay-only", snapshotAge: 10 * 24 * time.Hour, wantMirrorRefresh: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frontendHits, mirrorHits, communityHits atomic.Int32
			var loadNetworkCalls, dialCalls atomic.Int32
			mirrorFetched := make(chan struct{})
			var markFetched sync.Once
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

			baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, tc.snapshotAge, func(*http.Request) ([]byte, error) {
				mirrorHits.Add(1)
				markFetched.Do(func() { close(mirrorFetched) })
				return nil, errors.New("offline mirror")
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

			runCtx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()
			waitTimeout := "10ms"
			if tc.wantMirrorRefresh {
				waitTimeout = "5s"
			}

			app := &App{
				Stdout: &bytes.Buffer{},
				Stderr: &bytes.Buffer{},
				loadNetwork: func() (*networkconfig.Config, error) {
					loadNetworkCalls.Add(1)
					return baseNetwork, nil
				},
				receiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
					dialCalls.Add(1)
					if tc.wantMirrorRefresh {
						select {
						case <-mirrorFetched:
						case <-ctx.Done():
						case <-time.After(5 * time.Second):
							t.Error("timed out waiting for expired directory refresh")
						}
						cancelRun()
					}
					return nil, errors.New("stop dial")
				},
			}
			t.Cleanup(app.closeTerminalOutput)

			code := app.Run(runCtx, []string{"get", "-o", t.TempDir(), "--connectivity", tc.connectivity, "--wait-timeout", waitTimeout, rawLink})
			if code == ExitUsage {
				t.Fatalf("get exited with ExitUsage: stderr=%q", app.Stderr.(*bytes.Buffer).String())
			}
			if loadNetworkCalls.Load() != 1 || dialCalls.Load() == 0 {
				t.Fatalf("loadNetwork=%d dial=%d stderr=%q", loadNetworkCalls.Load(), dialCalls.Load(), app.Stderr.(*bytes.Buffer).String())
			}
			if (mirrorHits.Load() > 0) != tc.wantMirrorRefresh {
				t.Fatalf("mirrorHits=%d, wantRefresh=%t", mirrorHits.Load(), tc.wantMirrorRefresh)
			}
			if frontendHits.Load() != 0 || communityHits.Load() != 0 {
				t.Fatalf("unexpected probes: frontends=%d community=%d", frontendHits.Load(), communityHits.Load())
			}
		})
	}
}

func TestGetAliasLinkKeepsDirectoryRefreshAndSkipsFrontendsAndCommunity(t *testing.T) {
	var frontendHits, mirrorHits, communityHits atomic.Int32
	var loadNetworkCalls, dialCalls atomic.Int32
	mirrorFetched := make(chan struct{})
	var markFetched sync.Once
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

	baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, 0, func(*http.Request) ([]byte, error) {
		mirrorHits.Add(1)
		markFetched.Do(func() { close(mirrorFetched) })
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

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	app := &App{
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
		loadNetwork: func() (*networkconfig.Config, error) {
			loadNetworkCalls.Add(1)
			return baseNetwork, nil
		},
		receiverDial: func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
			dialCalls.Add(1)
			select {
			case <-mirrorFetched:
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Error("timed out waiting for alias link startup directory refresh")
			}
			cancelRun()
			return nil, errors.New("stop dial")
		},
	}
	t.Cleanup(app.closeTerminalOutput)

	code := app.Run(runCtx, []string{"get", "-o", t.TempDir(), "--wait-timeout", "5s", rawLink})
	if code == ExitUsage {
		t.Fatalf("get exited with ExitUsage: stderr=%q", app.Stderr.(*bytes.Buffer).String())
	}
	if loadNetworkCalls.Load() != 1 || dialCalls.Load() == 0 {
		t.Fatalf("loadNetwork=%d dial=%d stderr=%q", loadNetworkCalls.Load(), dialCalls.Load(), app.Stderr.(*bytes.Buffer).String())
	}
	if mirrorHits.Load() == 0 {
		t.Fatal("alias link did not trigger periodic startup directory refresh")
	}
	if frontendHits.Load() != 0 || communityHits.Load() != 0 {
		t.Fatalf("unexpected probes: frontends=%d community=%d", frontendHits.Load(), communityHits.Load())
	}
}

func TestReceiveNetworkPolicy(t *testing.T) {
	cases := []struct {
		name string
		req  receiveRequest
		want networkPolicy
	}{
		{
			name: "direct relay auto link refreshes directory when expired and disables frontends and community",
			req: receiveRequest{
				link:         link.Link{Relays: []string{"ws://127.0.0.1:18080/v2/ws"}},
				connectivity: engine.ConnectivityAuto,
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshWhenExpired,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
		{
			name: "direct relay p2p-only link refreshes directory when expired and disables frontends and community",
			req: receiveRequest{
				link:         link.Link{Relays: []string{"ws://127.0.0.1:18080/v2/ws"}},
				connectivity: engine.ConnectivityP2POnly,
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshWhenExpired,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
		{
			name: "direct relay-only link disables directory polling, frontend probes, and community",
			req: receiveRequest{
				link:         link.Link{Relays: []string{"ws://127.0.0.1:18080/v2/ws"}},
				connectivity: engine.ConnectivityRelayOnly,
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshManual,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
		{
			name: "alias auto link keeps periodic directory and disables frontend probes and community",
			req: receiveRequest{
				link:         link.Link{NodeAliases: []string{"jp1"}},
				connectivity: engine.ConnectivityAuto,
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshPeriodic,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
		{
			name: "alias relay-only link keeps periodic directory and disables frontend probes and community",
			req: receiveRequest{
				link:         link.Link{NodeAliases: []string{"jp1"}},
				connectivity: engine.ConnectivityRelayOnly,
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshPeriodic,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := receiveNetworkPolicy(tc.req); got != tc.want {
				t.Fatalf("receiveNetworkPolicy() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestShareNetworkPolicy(t *testing.T) {
	candidate := relayprofile.Candidate{PublicURL: "ws://127.0.0.1:18080/v2/ws"}
	cases := []struct {
		name string
		req  shareRequest
		want networkPolicy
	}{
		{
			name: "planned with built-in frontend keeps full network",
			req:  shareRequest{relayIntent: relayprofile.Plan([]relayprofile.Candidate{candidate})},
			want: networkPolicy{},
		},
		{
			name: "planned with explicit front-url skips frontend probes without losing aliases",
			req: shareRequest{
				relayIntent: relayprofile.Plan([]relayprofile.Candidate{candidate}),
				link:        shareLinkPresentation{frontURL: "https://front.example"},
			},
			want: networkPolicy{skipFrontendProbes: true},
		},
		{
			name: "planned with community off disables community subsystem",
			req: shareRequest{
				relayIntent: relayprofile.Plan([]relayprofile.Candidate{candidate}).WithoutCommunity(),
			},
			want: networkPolicy{disableCommunity: true},
		},
		{
			name: "explicit without front-url refreshes directory when expired and disables community",
			req:  shareRequest{relayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{candidate})},
			want: networkPolicy{
				directoryRefresh: networkdirectory.RefreshWhenExpired,
				disableCommunity: true,
			},
		},
		{
			name: "explicit with front-url refreshes directory when expired and disables frontend probes and community",
			req: shareRequest{
				relayIntent: relayprofile.UseExplicit([]relayprofile.Candidate{candidate}),
				link:        shareLinkPresentation{frontURL: "http://127.0.0.1:18080"},
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshWhenExpired,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
		{
			name: "configured-only without front-url refreshes directory when expired and disables community",
			req:  shareRequest{relayIntent: relayprofile.OnlyConfigured([]relayprofile.Candidate{candidate})},
			want: networkPolicy{
				directoryRefresh: networkdirectory.RefreshWhenExpired,
				disableCommunity: true,
			},
		},
		{
			name: "configured-only with front-url refreshes directory when expired and disables frontend probes and community",
			req: shareRequest{
				relayIntent: relayprofile.OnlyConfigured([]relayprofile.Candidate{candidate}),
				link:        shareLinkPresentation{frontURL: "http://127.0.0.1:18080"},
			},
			want: networkPolicy{
				directoryRefresh:   networkdirectory.RefreshWhenExpired,
				skipFrontendProbes: true,
				disableCommunity:   true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shareNetworkPolicy(tc.req); got != tc.want {
				t.Fatalf("shareNetworkPolicy() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestManagementCommandsBypassEngineAndUnsolicitedNetworkProbes(t *testing.T) {
	t.Run("resume list bypasses Engine and built-in network", func(t *testing.T) {
		loaded := false
		app := &App{
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
			Stdin:  strings.NewReader(""),
			// Invalid CleanupTimeout guarantees any accidental engine.New fails visibly.
			engineConfig: engine.Config{CleanupTimeout: -1},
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
		if loaded || app.application != nil {
			t.Fatalf("resume list loaded network (%t) or initialized Engine (%v)", loaded, app.application)
		}
	})

	t.Run("relay cancel bypasses Engine and built-in network", func(t *testing.T) {
		loaded := false
		app := &App{
			Stdout:       &bytes.Buffer{},
			Stderr:       &bytes.Buffer{},
			Stdin:        strings.NewReader(""),
			engineConfig: engine.Config{CleanupTimeout: -1},
			loadNetwork: func() (*networkconfig.Config, error) {
				loaded = true
				return nil, errors.New("unexpected network load")
			},
		}
		t.Cleanup(app.closeTerminalOutput)
		_ = app.Run(t.Context(), []string{"relay", "cancel", "https://relay.example"})
		if loaded || app.application != nil {
			t.Fatalf("relay cancel loaded network (%t) or initialized Engine (%v)", loaded, app.application)
		}
	})

	t.Run("relay add bypasses Engine, skips probes, and still delivers community paused notice", func(t *testing.T) {
		var frontendHits, mirrorHits, communityHits atomic.Int32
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
		baseNetwork := signedTestNetworkConfig(t, frontend.URL, bootstrap.URL, 0, func(*http.Request) ([]byte, error) {
			mirrorHits.Add(1)
			return nil, errors.New("unexpected mirror fetch")
		})

		const relayURL = "https://owned.example"
		now := time.Now().UTC()
		ownerPriv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{49}, ed25519.SeedSize))
		ownerPub := ownerPriv.Public().(ed25519.PublicKey)
		ownerDigest := sha256.Sum256(append([]byte("windshare/node-identity/v1\x00"), ownerPub...))
		enc := base64.RawURLEncoding.EncodeToString
		descPayload, err := json.Marshal(map[string]any{
			"version":        2,
			"node_id":        enc(ownerDigest[:]),
			"node_key":       enc(ownerPub),
			"relay_endpoint": "wss://owned.example/v2/ws",
			"platform":       "native",
			"services":       map[string]bool{"relay": true, "stun": false},
			"stun":           []string{},
			"issued_at":      now.Unix(),
			"expires_at":     now.Add(5 * time.Minute).Unix(),
			"public_relay":   serviceauthority.RelayDisabled,
			"console_url":    relayURL,
			"authority":      nil,
		})
		if err != nil {
			t.Fatal(err)
		}
		descSig := ed25519.Sign(ownerPriv, append([]byte(serviceauthority.DescriptorDomain), descPayload...))
		descriptor := map[string]any{
			"version":    2,
			"descriptor": enc(descPayload),
			"signature":  enc(descSig),
		}

		relayServer := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var resp any
			switch r.URL.Path {
			case "/.well-known/windshare":
				resp = descriptor
			case "/api/enrollments":
				resp = map[string]any{
					"enrollment_id":             "enroll-owned",
					"user_code":                 "OWND-1234",
					"verification_uri_complete": relayURL + "/?code=OWND-1234",
					"expires_at":                now.Add(time.Minute).UnixMilli(),
					"interval_ms":               5000,
				}
			case "/api/enrollments/claim":
				resp = map[string]string{"credential_id": "cred-1", "access_key": "owner-key", "role": "owner"}
			case "/api/enrollments/installed":
				resp = map[string]bool{"ok": true}
			default:
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(resp)
		}))

		settingsStore := relayconfig.FileStore{Path: filepath.Join(t.TempDir(), "config.json")}
		stderr := &bytes.Buffer{}
		app := &App{
			Stdout: &bytes.Buffer{},
			Stderr: stderr,
			loadNetwork: func() (*networkconfig.Config, error) {
				return baseNetwork, nil
			},
			engineConfig: engine.Config{
				// Invalid CleanupTimeout guarantees any accidental engine.New fails visibly.
				CleanupTimeout: -1,
				RelaySetup: relaysetup.Dependencies{
					Store:      relaysetup.FileStore{Settings: settingsStore},
					HTTP:       relayServer.Client(),
					PublicHTTP: relayServer.Client(),
					Now:        func() time.Time { return now },
				},
			},
		}
		t.Cleanup(app.closeTerminalOutput)

		code := app.Run(t.Context(), []string{"relay", "add", relayURL, "--no-browser"})
		if code != ExitOK {
			t.Fatalf("relay add exit=%d stderr=%q", code, stderr.String())
		}
		if app.application != nil {
			t.Fatal("relay add unexpectedly initialized Engine")
		}
		if mirrorHits.Load() != 0 || frontendHits.Load() != 0 || communityHits.Load() != 0 {
			t.Fatalf("relay add triggered unsolicited probes: mirrors=%d frontends=%d community=%d",
				mirrorHits.Load(), frontendHits.Load(), communityHits.Load())
		}
		if !strings.Contains(stderr.String(), communityPausedMessage) {
			t.Fatalf("relay add did not deliver pending community paused notice: %q", stderr.String())
		}
	})
}
