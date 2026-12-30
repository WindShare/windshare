package networkdoctor

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/core/nodedirectory"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func checkFor(t *testing.T, r Report, kind Kind) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.Kind == kind {
			return c
		}
	}
	t.Fatalf("missing %s in %+v", kind, r)
	return Check{}
}

func signedNetwork(t *testing.T) *networkconfig.Config {
	t.Helper()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	root, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	online, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	roots := []nodedirectory.Root{{ID: "root", Key: root}}
	pub := base64.RawURLEncoding.EncodeToString(online)
	cert, err := nodedirectory.Certify(nodedirectory.Certificate{Format: 1, Network: "test", Generation: 1, Key: pub, NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(24 * time.Hour)}, "root", signer)
	if err != nil {
		t.Fatal(err)
	}
	data, err := nodedirectory.Sign(nodedirectory.Payload{
		Format: 1, Network: "test", Generation: 1, Serial: 1, IssuedAt: now, ExpiresAt: now.Add(time.Hour),
		Nodes:      []nodedirectory.Node{{Alias: "jp1", NodeKey: pub, Relay: "https://relay.example", Roles: []string{"relay", "stun"}, STUN: []string{"stun:192.0.2.1:3478"}, Zone: "global", Region: "jp", Provider: "a", Operator: "test", CapacityMbps: 50, Status: nodedirectory.Active}},
		PublicSTUN: []nodedirectory.STUNEndpoint{{URL: "stun:192.0.2.2:3478", Region: "us", Provider: "b", FailureDomain: "other"}},
	}, cert, key, roots)
	if err != nil {
		t.Fatal(err)
	}
	return &networkconfig.Config{Directory: networkdirectory.Config{
		Network: "test", Roots: roots, Embedded: data, Now: func() time.Time { return now }, Mirrors: []string{"https://mirror.example"},
		Fetch: func(*http.Request) ([]byte, error) { panic("unexpected mirror request") },
	}}
}

func TestSelectedModeKeepsLocalSTUNWhenNoRelayEnabled(t *testing.T) {
	n := signedNetwork(t)
	d := Doctor{source: state{}, Network: func() (*networkconfig.Config, error) { return n, nil }, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{ConfiguredOnly: true, Profiles: []relayprofile.Candidate{{PublicURL: "https://disabled.example"}}}, nil
	}}
	plan := d.plan(t.Context())
	if plan.scope != EnabledSavedOnly || len(plan.relays) != 0 || !slices.Contains(plan.checks, skipped(Relay, NoEnabledRelay)) {
		t.Fatal(plan)
	}
	local := netip.MustParseAddrPort("192.0.2.3:1234")
	checks := probeSTUN(t.Context(), testBinding{}, [2]netip.AddrPort{local}, plan.pool)
	if len(checks) != icepolicy.EndpointsPerProfile {
		t.Fatal(checks)
	}
	for _, check := range checks {
		if check.Source != DirectorySTUN || check.Reason != TimedOut {
			t.Fatal(checks)
		}
	}
	n.Directory.Now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }
	report := d.Run(t.Context(), true)
	if report.HasErrors() || checkFor(t, report, Directory).Reason != DirectoryExpired || checkFor(t, report, Relay).Reason != NoEnabledRelay {
		t.Fatal(report)
	}
}

func TestAutomaticRelayProbeDistinguishesEmptyScopeFromDiscoveryFailure(t *testing.T) {
	d := Doctor{Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{Profiles: []relayprofile.Candidate{}}, nil
	}}
	p := d.plan(t.Context())
	if p.scope != SavedAndInitialOfficial || !slices.Contains(p.checks, skipped(Relay, NoRelayProbeTarget)) {
		t.Fatal(p)
	}
	d.Network = func() (*networkconfig.Config, error) { return nil, errors.New("invalid directory configuration") }
	p = d.plan(t.Context())
	if !slices.Contains(p.checks, skipped(Relay, NetworkInvalid)) || !slices.Contains(p.checks, inspectionError(Directory, NetworkInvalid)) {
		t.Fatal(p)
	}
}

func TestDirectorySTUNSkipsUnrepresentedFamily(t *testing.T) {
	n := signedNetwork(t)
	d := Doctor{Network: func() (*networkconfig.Config, error) { return n, nil }}
	directory, _, check := d.directory(t.Context(), networkdirectory.LocalOnly)
	if check.Status != Passed {
		t.Fatal(check)
	}
	v4 := netip.MustParseAddrPort("192.0.2.3:1234")
	v6 := netip.MustParseAddrPort("[2001:db8::3]:1234")
	checks := probeSTUN(t.Context(), testBinding{}, [2]netip.AddrPort{v4, v6}, icepolicy.DirectoryPool(directory))
	want := skipped(STUN, NoSTUN)
	want.Local = v6.Addr().String()
	if len(checks) != icepolicy.EndpointsPerProfile+1 || checks[len(checks)-1] != want {
		t.Fatal(checks)
	}
}

func TestProbeDirectoryRefreshBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := signedNetwork(t)
		fallback := n.Directory.Embedded
		n.Directory.Embedded = nil
		n.Directory.Mirrors = []string{"https://a.example", "https://b.example"}
		const backup = "https://backup.example"
		n.Directory.FallbackMirrors = []string{backup}
		n.Directory.Fetch = func(req *http.Request) ([]byte, error) {
			if req.URL.String() == backup {
				return fallback, nil
			}
			if req.Header.Get("Cache-Control") != "no-cache" {
				t.Error("diagnostics did not use the explicit live refresh policy")
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		d := Doctor{source: state{}, Network: func() (*networkconfig.Config, error) { return n, nil }, Settings: func() (relayconfig.Config, error) {
			return relayconfig.Config{Profiles: []relayprofile.Candidate{}}, nil
		}}
		plan := d.plan(t.Context())
		if plan.scope != SavedAndInitialOfficial || len(plan.relays) != 1 || plan.relays[0].source != OfficialRelay || plan.checks[0].Status != Passed {
			t.Fatal(plan)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		report := d.Run(ctx, true)
		if checkFor(t, report, Directory) != skipped(Directory, TimedOut) || checkFor(t, report, Relay) != skipped(Relay, TimedOut) || checkFor(t, report, Inspection) != inspectionError(Inspection, TimedOut) {
			t.Fatal(report)
		}
	})
}

type unreadableCache struct{ networkdirectory.MemoryCache }

func (*unreadableCache) Load(context.Context) (networkdirectory.Record, error) {
	return networkdirectory.Record{}, os.ErrPermission
}

func TestDirectoryErrorsKeepIndependentRelayEvidence(t *testing.T) {
	n := signedNetwork(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer server.Close()
	d := Doctor{source: state{}, Network: func() (*networkconfig.Config, error) { return n, nil }, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{Profiles: []relayprofile.Candidate{{PublicURL: server.URL}}, SelectionOrder: []string{server.URL}}, nil
	}}
	cache := &networkdirectory.MemoryCache{}
	_, err := cache.Update(t.Context(), func(networkdirectory.Record) (networkdirectory.Record, error) {
		return networkdirectory.Record{Envelope: []byte("broken")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	n.Directory.Embedded = nil
	fetches := 0
	n.Directory.Fetch = func(*http.Request) ([]byte, error) { fetches++; return nil, errors.New("offline") }
	for _, tc := range []struct {
		cache  networkdirectory.Cache
		reason Reason
		local  bool
	}{
		{cache, TrustStateInvalid, true},
		{&unreadableCache{}, TrustStateUnreadable, true},
		{nil, DirectoryRefreshFailed, false},
	} {
		n.Directory.Cache = tc.cache
		r := d.Run(t.Context(), true)
		if r.HasErrors() != tc.local || checkFor(t, r, Directory).Reason != tc.reason || checkFor(t, r, Relay).HTTPStatus != http.StatusServiceUnavailable {
			t.Fatal(tc, r)
		}
		if tc.local && fetches != 0 {
			t.Fatal("trusted a mirror over unreadable history")
		}
	}
	if fetches != 1 {
		t.Fatal(fetches)
	}
}

type failedSource struct{}

func (failedSource) Snapshot(context.Context) (networkstate.State, error) {
	return networkstate.State{}, os.ErrPermission
}

func TestIndependentInspectionErrorsSurvive(t *testing.T) {
	d := Doctor{source: failedSource{}, Settings: func() (relayconfig.Config, error) { return relayconfig.Config{}, relayconfig.ErrConfig }}
	r := d.Run(t.Context(), true)
	if !r.HasErrors() || checkFor(t, r, Interfaces).Reason != SnapshotUnavailable || checkFor(t, r, Settings).Reason != SettingsInvalid ||
		checkFor(t, r, UDP) != skipped(UDP, SnapshotUnavailable) {
		t.Fatal(r)
	}
}

func TestRelayEvidenceIdentifiesSavedMountWithoutExposingURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/private/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	a, b := server.URL+"/private/v2/ws?ticket=hidden", server.URL+"/second"
	d := Doctor{source: state{}, Settings: func() (relayconfig.Config, error) {
		return relayconfig.Config{ConfiguredOnly: true, Profiles: []relayprofile.Candidate{{PublicURL: b}, {PublicURL: "https://disabled.example"}, {PublicURL: a}}, SelectionOrder: []string{a, b}}, nil
	}}
	r := d.Run(t.Context(), true)
	relays := slices.DeleteFunc(slices.Clone(r.Checks), func(c Check) bool { return c.Kind != Relay })
	if r.HasErrors() || len(relays) != 2 || relays[0].ProfileNumber != 3 || relays[1].ProfileNumber != 1 || relays[0].Source != SavedRelay || relays[0].HTTPStatus != 404 || relays[0].Reason != WebSocketRouteMissing || relays[1].HTTPStatus != 503 || relays[1].Reason != WebSocketRejected {
		t.Fatal(r)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), "hidden") || strings.Contains(string(data), "private") || strings.Contains(string(data), "second") {
		t.Fatal("mount or admission query exposed", err)
	}
}
