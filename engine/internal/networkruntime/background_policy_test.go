package networkruntime

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func signedDirectoryWithSTUN(t *testing.T, now time.Time, serial uint64, age time.Duration) ([]nodedirectory.Root, []byte) {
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
	payload := nodedirectory.Payload{
		Format:     1,
		Network:    "test",
		Generation: 1,
		Serial:     serial,
		IssuedAt:   now.Add(-age),
		ExpiresAt:  now.Add(-age + 24*time.Hour),
		Nodes: []nodedirectory.Node{{
			Alias:        "cn1",
			NodeKey:      base64.RawURLEncoding.EncodeToString(online.Public().(ed25519.PublicKey)),
			Relay:        "https://cn1.example",
			STUN:         []string{"stun:cn1.example:3478"},
			Roles:        []string{"relay", "stun"},
			Zone:         "cn",
			Region:       "cn-wuhan",
			Provider:     "provider",
			Operator:     "official",
			CapacityMbps: 100,
			Status:       nodedirectory.Active,
		}},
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

	roots, embedded := signedDirectoryWithSTUN(t, now, 1, 0)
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
			SkipFrontendProbes:     true,
			SkipCommunityDiscovery: true,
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

func TestSkipCommunityDiscoverySkipsBootstrapAndOwnerProbesWhileKeepingDirectorySTUN(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var bootstrapHits, ownerHits atomic.Int32
	bootstrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		bootstrapHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer bootstrap.Close()
	ownerRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ownerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ownerRelay.Close()

	ownerKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{25}, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	settingsPath := filepath.Join(t.TempDir(), "config.json")
	if err := (relayconfig.FileStore{Path: settingsPath}).Save(relayconfig.Config{
		Profiles: []relayprofile.Candidate{{
			PublicURL: ownerRelay.URL,
			Role:      relayprofile.Owner,
			AccessKey: "owner-key",
			Node: relayprofile.NodeIdentity{
				Platform: "native",
				NodeKey:  base64.RawURLEncoding.EncodeToString(ownerKey),
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	roots, embedded := signedDirectoryWithSTUN(t, now, 1, 0)
	r, err := New(&networkconfig.Config{
		CommunitySettingsPath: settingsPath,
		BootstrapNodes:        []string{bootstrap.URL},
		Directory: networkdirectory.Config{
			Network:     "test",
			Roots:       roots,
			Embedded:    embedded,
			Mirrors:     []string{"https://mirror.example/directory"},
			RefreshMode: networkdirectory.RefreshManual,
			Fetch: func(*http.Request) ([]byte, error) {
				t.Error("unexpected mirror fetch in RefreshManual")
				return nil, errors.New("unexpected")
			},
		},
		Background: networkconfig.BackgroundPolicy{
			SkipFrontendProbes:     true,
			SkipCommunityDiscovery: true,
		},
	}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool := r.ICEPool()
	r.Close()

	if r.community != nil {
		t.Fatal("SkipCommunityDiscovery unexpectedly constructed community pool")
	}
	if bootstrapHits.Load() != 0 || ownerHits.Load() != 0 {
		t.Fatalf("SkipCommunityDiscovery issued probes: bootstrap=%d owner=%d", bootstrapHits.Load(), ownerHits.Load())
	}
	primary := icepolicy.SelectAttemptProfile(pool, icepolicy.SelectionRequest{
		NetworkGenerationID: "1", WaveID: "w", Now: now, IPv4: true,
	}, icepolicy.GenerationFacts{}).URLs()
	if !slices.Contains(primary, "stun:cn1.example:3478") {
		t.Fatalf("ICEPool missing local verified directory STUN: %v", primary)
	}
}
