package networkruntime

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func writeCachedCommunityPeer(t *testing.T, settingsPath string, now time.Time, host string, seedByte byte) {
	t.Helper()
	data, err := os.ReadFile("../../../testdata/network/authority.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Descriptor struct{ Descriptor string } }
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	basePayload, err := enc.DecodeString(fixture.Descriptor.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(basePayload, &d); err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seedByte}, ed25519.SeedSize))
	pub := key.Public().(ed25519.PublicKey)
	digest := sha256.Sum256(append([]byte("windshare/node-identity/v1\x00"), pub...))
	d["node_key"] = enc.EncodeToString(pub)
	d["node_id"] = enc.EncodeToString(digest[:])
	d["relay_endpoint"] = "wss://" + host + "/v2/ws"
	d["authority"], d["platform"], d["issued_at"], d["expires_at"] = nil, "native", now.Unix(), now.Add(24*time.Hour).Unix()
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(key, append([]byte(serviceauthority.GossipDomain), payload...))
	raw, err := json.Marshal([]any{map[string]any{
		"version":    2,
		"descriptor": enc.EncodeToString(payload),
		"signature":  enc.EncodeToString(sig),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := statefile.Write(t.Context(), filepath.Join(statefile.StateDirectory(settingsPath), "community-peers.json"), raw); err != nil {
		t.Fatal(err)
	}
}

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
		LinkHost:           frontend.URL,
		BackupEntry:        frontend.URL,
		SkipFrontendProbes: true,
		DisableCommunity:   true,
		Directory: networkdirectory.Config{
			Network:     "test",
			Roots:       roots,
			Embedded:    embedded,
			RefreshMode: networkdirectory.RefreshManual,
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

func TestDisableCommunityDisablesSubsystemWhilePreservingConfigAndDirectorySTUN(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var bootstrapHits, ownerHits, pausedNotices atomic.Int32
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
	ownerKeyEncoded := base64.RawURLEncoding.EncodeToString(ownerKey)
	settingsPath := filepath.Join(t.TempDir(), "config.json")
	if err := (relayconfig.FileStore{Path: settingsPath}).Replace(relayconfig.Config{
		Profiles: []relayprofile.Candidate{{
			PublicURL: ownerRelay.URL,
			Role:      relayprofile.Owner,
			AccessKey: "owner-key",
			Node: relayprofile.NodeIdentity{
				Platform: "native",
				NodeKey:  ownerKeyEncoded,
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := statefile.Transact(t.Context(), settingsPath, func(tx *statefile.Transaction) error {
		data, err := json.Marshal(relayconfig.Eligibility{
			Disabled: map[string]bool{ownerKeyEncoded: true},
			Paused:   true,
			Notified: false,
		})
		if err != nil {
			return err
		}
		return tx.Put(statefile.CommunityEligibility, data)
	}); err != nil {
		t.Fatal(err)
	}
	// Separate clean settings dir (no paused eligibility) with a valid cached
	// community peer proves DisableCommunity itself blocks cache loading,
	// foreground Plan() selection/bootstrap, and Unavailability() fallback.
	cachedSettingsPath := filepath.Join(t.TempDir(), "config.json")
	writeCachedCommunityPeer(t, cachedSettingsPath, now, "cached-community.example", 31)

	roots, embedded := signedDirectoryWithSTUN(t, now, 1, 0)
	r, err := New(&networkconfig.Config{
		LinkHost:              "https://front.example",
		SkipFrontendProbes:    true,
		CommunitySettingsPath: settingsPath,
		CommunityPaused:       func() { pausedNotices.Add(1) },
		BootstrapNodes:        []string{bootstrap.URL},
		DisableCommunity:      true,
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
	}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}

	r.RelaySettingsChanged(t.Context())
	pool := r.ICEPool()
	r.Close()

	if r.community != nil {
		t.Fatal("DisableCommunity unexpectedly constructed community pool")
	}
	if r.config.CommunitySettingsPath != settingsPath || !slices.Equal(r.config.BootstrapNodes, []string{bootstrap.URL}) {
		t.Fatalf("DisableCommunity altered raw config: path=%q seeds=%v", r.config.CommunitySettingsPath, r.config.BootstrapNodes)
	}
	if bootstrapHits.Load() != 0 || ownerHits.Load() != 0 {
		t.Fatalf("DisableCommunity issued probes: bootstrap=%d owner=%d", bootstrapHits.Load(), ownerHits.Load())
	}
	if pausedNotices.Load() != 0 {
		t.Fatalf("DisableCommunity delivered %d pause notices via RelaySettingsChanged, want 0", pausedNotices.Load())
	}
	primary := icepolicy.SelectAttemptProfile(pool, icepolicy.SelectionRequest{
		NetworkGenerationID: "1", WaveID: "w", Now: now, IPv4: true,
	}, icepolicy.GenerationFacts{}).URLs()
	if !slices.Contains(primary, "stun:cn1.example:3478") {
		t.Fatalf("ICEPool missing local verified directory STUN: %v", primary)
	}

	// With unpaused settings and a valid cached community peer on disk,
	// DisableCommunity must still exclude community candidates from Plan() and
	// Unavailability() and avoid foreground bootstrap probes.
	withDir, err := New(&networkconfig.Config{
		LinkHost:              "https://front.example",
		SkipFrontendProbes:    true,
		CommunitySettingsPath: cachedSettingsPath,
		BootstrapNodes:        []string{bootstrap.URL},
		DisableCommunity:      true,
		Directory: networkdirectory.Config{
			Network:     "test",
			Roots:       roots,
			Embedded:    embedded,
			RefreshMode: networkdirectory.RefreshManual,
		},
	}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sel, err := withDir.Plan(t.Context(), relayprofile.Plan(nil), "")
	withDir.Close()
	if err != nil {
		t.Fatalf("Plan with official directory failed: %v", err)
	}
	for _, candidate := range sel.Plan.NetworkCandidates() {
		if candidate.Source == relayplan.Community {
			t.Fatalf("DisableCommunity unexpectedly selected community candidate %+v", candidate)
		}
	}

	noDir, err := New(&networkconfig.Config{
		LinkHost:              "https://front.example",
		SkipFrontendProbes:    true,
		CommunitySettingsPath: cachedSettingsPath,
		BootstrapNodes:        []string{bootstrap.URL},
		DisableCommunity:      true,
		Directory:             networkdirectory.Config{Network: "test"},
	}, func() time.Time { return now }, "", diagnostics.Sink{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer noDir.Close()
	if failure := noDir.Unavailability(); failure == nil || failure.Reason != networkdirectory.Unprovisioned {
		t.Fatalf("Unavailability() without directory = %+v, want Unprovisioned", failure)
	}
	if _, err := noDir.Plan(t.Context(), relayprofile.Plan(nil), ""); err == nil {
		t.Fatal("Plan() without directory unexpectedly succeeded via community fallback")
	}
	if bootstrapHits.Load() != 0 || ownerHits.Load() != 0 {
		t.Fatalf("DisableCommunity issued foreground bootstrap probes: bootstrap=%d owner=%d", bootstrapHits.Load(), ownerHits.Load())
	}
}
