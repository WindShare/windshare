package networkruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

func signedDirectoryWithSTUN(t *testing.T, now time.Time, serial uint64, age time.Duration, withSTUN bool) ([]nodedirectory.Root, []byte) {
	t.Helper()
	root := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{21}, ed25519.SeedSize))
	online := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{22}, ed25519.SeedSize))
	roots := []nodedirectory.Root{{ID: "root", Key: root.Public().(ed25519.PublicKey)}}
	cert, err := nodedirectory.Certify(nodedirectory.Certificate{
		Format:     1,
		Network:    "test",
		Generation: 1,
		Key:        base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
		NotBefore:  now.Add(-age - time.Hour),
		ExpiresAt:  now.Add(30 * 24 * time.Hour),
	}, "root", root)
	if err != nil {
		t.Fatal(err)
	}
	node := nodedirectory.Node{
		Alias:        "cn1",
		NodeKey:      base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
		Relay:        "https://cn1.example",
		Roles:        []string{"relay"},
		Zone:         "cn",
		Region:       "cn-wuhan",
		Provider:     "provider",
		Operator:     "official",
		CapacityMbps: 100,
		Status:       nodedirectory.Active,
	}
	if withSTUN {
		node.Roles = []string{"relay", "stun"}
		node.STUN = []string{"stun:cn1.example:3478"}
	}
	payload := nodedirectory.Payload{
		Format:     1,
		Network:    "test",
		Generation: 1,
		Serial:     serial,
		IssuedAt:   now.Add(-age),
		ExpiresAt:  now.Add(-age + 24*time.Hour),
		Nodes:      []nodedirectory.Node{node},
	}
	envelope, err := nodedirectory.Sign(payload, cert, online, roots)
	if err != nil {
		t.Fatal(err)
	}
	return roots, envelope
}

func TestSkipFrontendProbesPreservesFrontendIdentityAndAliases(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var headHits atomic.Int32
	frontend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		headHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer frontend.Close()

	roots, embedded := signedDirectoryWithSTUN(t, now, 1, 0, true)
	r, err := New(&networkconfig.Config{
		LinkHost:    frontend.URL,
		BackupEntry: frontend.URL,
		Directory: networkdirectory.Config{
			Network:     "test",
			Roots:       roots,
			Embedded:    embedded,
			RefreshMode: networkdirectory.RefreshManual,
		},
		Background: networkconfig.BackgroundPolicy{
			SkipFrontendProbes: true,
			SkipAccountService: true,
			CommunityDiscovery: networkconfig.CommunityDiscoveryDisabled,
		},
	}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Exercise both startup and explicit network change paths.
	r.checkFrontends()
	if headHits.Load() != 0 {
		t.Fatalf("SkipFrontendProbes issued %d HEAD requests, want 0", headHits.Load())
	}

	// LinkHost identity remains intact for both default frontend selection and explicit alias eligibility.
	for _, explicit := range []string{"", frontend.URL} {
		sel, err := r.Plan(t.Context(), relayprofile.Plan(nil), explicit)
		if err != nil {
			t.Fatalf("Plan(explicit=%q) failed: %v", explicit, err)
		}
		if sel.Frontend != frontend.URL {
			t.Fatalf("Plan(explicit=%q) Frontend = %q, want %q", explicit, sel.Frontend, frontend.URL)
		}
		var capLink link.Link
		sel.PublishRelayHints(&capLink, []string{"https://cn1.example"})
		if !slices.Equal(capLink.NodeAliases, []string{"cn1"}) {
			t.Fatalf("Plan(explicit=%q) lost alias eligibility: aliases=%v relays=%v", explicit, capLink.NodeAliases, capLink.Relays)
		}
	}
}

func TestSkipAccountServiceOmitsAccountsWithoutMutatingAuthority(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	rootKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{23}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	var authorityKey [32]byte
	copy(authorityKey[:], rootKey)
	cfg := &networkconfig.Config{
		Authority: &account.Config{
			URL:   "https://api.example",
			Root:  authorityKey,
			Store: &account.MemoryStore{},
		},
		Directory: networkdirectory.Config{Network: "test"},
		Background: networkconfig.BackgroundPolicy{
			SkipFrontendProbes: true,
			SkipAccountService: true,
			CommunityDiscovery: networkconfig.CommunityDiscoveryDisabled,
		},
	}
	r, err := New(cfg, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Accounts() != nil {
		t.Fatal("SkipAccountService unexpectedly initialized account service")
	}
	if cfg.Authority == nil {
		t.Fatal("Authority config was unexpectedly mutated")
	}
}

func TestCommunityDiscoverySTUNFallbackBehavior(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("skips community pull when signed directory already supplies STUN", func(t *testing.T) {
		var pullHits atomic.Int32
		seedServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			pullHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer seedServer.Close()

		roots, embedded := signedDirectoryWithSTUN(t, now, 1, 0, true)
		r, err := New(&networkconfig.Config{
			BootstrapNodes: []string{seedServer.URL},
			Directory: networkdirectory.Config{
				Network:     "test",
				Roots:       roots,
				Embedded:    embedded,
				Mirrors:     []string{"https://mirror.example/directory"},
				RefreshMode: networkdirectory.RefreshWhenExpired,
				Fetch: func(*http.Request) ([]byte, error) {
					t.Error("unexpected mirror fetch while embedded snapshot is usable")
					return nil, errors.New("unexpected")
				},
			},
			Background: networkconfig.BackgroundPolicy{
				SkipFrontendProbes: true,
				SkipAccountService: true,
				CommunityDiscovery: networkconfig.CommunityDiscoverySTUNFallback,
			},
		}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Run refresh synchronously once to assert deterministically without timing races.
		r.refreshCommunitySTUNFallback()
		r.Close()
		if pullHits.Load() != 0 {
			t.Fatalf("community pull hits = %d, want 0 when directory has STUN", pullHits.Load())
		}
	})

	t.Run("joins directory recovery before falling back to community", func(t *testing.T) {
		var pullHits, mirrorHits atomic.Int32
		seedServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			pullHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer seedServer.Close()

		roots, expired := signedDirectoryWithSTUN(t, now, 1, 10*24*time.Hour, true)
		_, fresh := signedDirectoryWithSTUN(t, now, 2, 0, true)
		r, err := New(&networkconfig.Config{
			BootstrapNodes: []string{seedServer.URL},
			Directory: networkdirectory.Config{
				Network:     "test",
				Roots:       roots,
				Embedded:    expired,
				Mirrors:     []string{"https://mirror.example/directory"},
				RefreshMode: networkdirectory.RefreshWhenExpired,
				Fetch: func(*http.Request) ([]byte, error) {
					mirrorHits.Add(1)
					return fresh, nil
				},
			},
			Background: networkconfig.BackgroundPolicy{
				SkipFrontendProbes: true,
				SkipAccountService: true,
				CommunityDiscovery: networkconfig.CommunityDiscoverySTUNFallback,
			},
		}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.refreshCommunitySTUNFallback()
		pool := r.ICEPool()
		r.Close()

		if mirrorHits.Load() == 0 {
			t.Fatal("expired directory did not refresh from mirror")
		}
		if pullHits.Load() != 0 {
			t.Fatalf("community pull hits = %d, want 0 after directory recovery", pullHits.Load())
		}
		primary := icepolicy.SelectAttemptProfile(pool, icepolicy.SelectionRequest{
			NetworkGenerationID: "1", WaveID: "w", Now: now, IPv4: true,
		}, icepolicy.GenerationFacts{}).URLs()
		if !slices.Contains(primary, "stun:cn1.example:3478") {
			t.Fatalf("ICEPool missing recovered official STUN: %v", primary)
		}
	})

	t.Run("warms host-only community STUN without ws dial when directory mirrors fail", func(t *testing.T) {
		var gossip, live json.RawMessage
		var wsHits atomic.Int32
		peerServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/discovery/v1/peers":
				_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
			case "/.well-known/windshare":
				_, _ = w.Write(live)
			case "/v2/ws":
				wsHits.Add(1)
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer peerServer.Close()

		_, port, _ := net.SplitHostPort(strings.TrimPrefix(peerServer.URL, "https://"))
		identity := "wss://stun-fallback.example.com:" + port + "/v2/ws"
		gossip = makeCommunityPeerEnvelope(t, 65, identity, "stun-fallback.example.com", serviceauthority.GossipDomain, now, 24*time.Hour, true)
		live = makeCommunityPeerEnvelope(t, 65, identity, "stun-fallback.example.com", serviceauthority.DescriptorDomain, now, 5*time.Minute, true)

		roots, expired := signedDirectoryWithSTUN(t, now, 1, 10*24*time.Hour, true)
		r, err := New(nil, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		r.config = networkconfig.Config{
			BootstrapNodes: []string{"https://stun-fallback.example.com:" + port},
			Background: networkconfig.BackgroundPolicy{
				SkipFrontendProbes: true,
				SkipAccountService: true,
				CommunityDiscovery: networkconfig.CommunityDiscoverySTUNFallback,
			},
		}
		r.directory, err = networkdirectory.New(networkdirectory.Config{
			Network:     "test",
			Roots:       roots,
			Embedded:    expired,
			Mirrors:     []string{"https://mirror.example/directory"},
			RefreshMode: networkdirectory.RefreshManual,
			Now:         r.now,
			Fetch: func(*http.Request) ([]byte, error) {
				return nil, errors.New("official mirrors offline")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		local := netip.MustParseAddr("127.0.0.1")
		r.community = community.New(filepath.Join(t.TempDir(), "config.json"), publicdial.Policy{
			Permit:          func(a netip.Addr) bool { return a == local },
			Lookup:          func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{local}, nil },
			TLSClientConfig: peerServer.Client().Transport.(*http.Transport).TLSClientConfig,
		}, r.now, diagnostics.Sink{})

		r.refreshCommunitySTUNFallback()
		if wsHits.Load() != 0 {
			t.Fatalf("STUN fallback dialed /v2/ws %d times, want 0", wsHits.Load())
		}
		fallbackSTUN := icepolicy.SelectAttemptProfile(r.ICEPool(), icepolicy.SelectionRequest{
			NetworkGenerationID: "1",
			WaveID:              "w",
			Now:                 now,
			IPv4:                true,
			UsedEndpointIDs:     []string{"shipped-google-stun", "public-cloudflare-stun", "public-twilio-stun"},
		}, icepolicy.GenerationFacts{}).URLs()
		if !slices.Equal(fallbackSTUN, []string{"stun:127.0.0.1:3478"}) {
			t.Fatalf("community fallback STUN = %v, want [stun:127.0.0.1:3478]", fallbackSTUN)
		}
	})
}
