package networkruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

func communityTestOrigin(srv *httptest.Server) string {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	return "https://example.com:" + port
}

func communityRelayServer(t *testing.T, now time.Time, keySeed byte) (*httptest.Server, json.RawMessage) {
	t.Helper()
	var gossip, live json.RawMessage
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/discovery/v1/peers":
			_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
		case "/.well-known/windshare":
			_, _ = w.Write(live)
		case "/v2/ws":
			ws, err := websocket.Accept(w, req, &websocket.AcceptOptions{OriginPatterns: []string{"front.example"}})
			if err == nil {
				_ = ws.CloseNow()
			}
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	seed := communityTestOrigin(srv)
	identity := "wss://" + strings.TrimPrefix(seed, "https://") + "/v2/ws"
	gossip = makeCommunityPeerEnvelope(t, keySeed, identity, "example.com", serviceauthority.GossipDomain, now, 24*time.Hour, false)
	live = makeCommunityPeerEnvelope(t, keySeed, identity, "example.com", serviceauthority.DescriptorDomain, now, 5*time.Minute, false)
	return srv, gossip
}

func coldCommunityRelay(t *testing.T, r *Runtime) (string, json.RawMessage) {
	t.Helper()
	srv, gossip := communityRelayServer(t, r.now(), 92)
	r.community = community.New("", localCommunityClient(srv), r.now, diagnostics.Sink{})
	return communityTestOrigin(srv), gossip
}

func localCommunityClient(srv *httptest.Server) *publicdial.CommunityClient {
	local := netip.MustParseAddr("127.0.0.1")
	return publicdial.Policy{
		Permit:          func(a netip.Addr) bool { return a == local },
		Lookup:          func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{local}, nil },
		TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}.CommunityClient()
}

func TestConfiguredRegistrationAndOriginProbesShareDeadlines(t *testing.T) {
	r := fixtureRuntime(t)
	start := r.now().Truncate(time.Second)
	now := start
	r.now = func() time.Time { return now }
	var upgrades atomic.Int32
	var gossip, live json.RawMessage
	until := start.Add(time.Hour)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/discovery/v1/peers":
			_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
		case "/.well-known/windshare":
			_, _ = w.Write(live)
		case "/v2/ws":
			upgrades.Add(1)
			w.Header().Set("Retry-After", until.UTC().Format(http.TimeFormat))
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	seed := communityTestOrigin(srv)
	id := "wss://" + strings.TrimPrefix(seed, "https://") + "/v2/ws"
	gossip = makeCommunityPeerEnvelope(t, 92, id, "example.com", serviceauthority.GossipDomain, start, 24*time.Hour, true)
	live = makeCommunityPeerEnvelope(t, 92, id, "example.com", serviceauthority.DescriptorDomain, start, 5*time.Minute, true)
	r.community = community.NewWithDeadlines("", localCommunityClient(srv), r.now, diagnostics.Sink{}, &r.health.deadlines)
	explicit := func() Selection {
		s, err := r.Plan(t.Context(), relayprofile.UseExplicit([]relayprofile.Candidate{{PublicURL: seed + "/"}}), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.ReleaseAuthorization)
		return s
	}
	first := explicit()
	record := r.Observer(first, diagnostics.Sink{})
	// The share may stop after the upgrade but before a final AttemptFailed.
	record(first.Plan.Configured[0].URL, relayset.Attempt{State: relayset.AttemptStage, Stage: relayv2.DialStageWebSocket,
		Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute}})
	scope := r.scope(r.config.LinkHost)
	r.community.Refresh(t.Context(), scope, community.Seeds{Configured: []string{seed}})
	err := r.community.Verify(t.Context(), scope, id)
	if wait, ok := errors.AsType[*relayretry.Deferred](err); !ok || !wait.Until.Equal(start.Add(time.Minute)) || upgrades.Load() != 0 {
		t.Fatalf("configured deadline bypassed: %v, upgrades=%d", err, upgrades.Load())
	}
	if len(r.community.STUN(scope.Generation)) != 1 {
		t.Fatal("independent STUN proof suppressed")
	}
	now = start.Add(time.Minute)
	err = r.community.Verify(t.Context(), scope, id)
	if wait, ok := errors.AsType[*relayretry.Deferred](err); !ok || !wait.Until.Equal(until) || upgrades.Load() != 1 {
		t.Fatalf("probe did not honor HTTP date: %v, upgrades=%d", err, upgrades.Load())
	}
	if got := explicit().Plan.Configured[0]; !got.ServerRetryAt.Equal(until) || !got.CooldownUntil.IsZero() {
		t.Fatalf("configured share did not inherit only the probe deadline: %+v", got)
	}
}

func TestColdCommunityCanPublishAlongsideUnreachableOfficialDirectory(t *testing.T) {
	r := fixtureRuntime(t)
	seed, _ := coldCommunityRelay(t, r)
	r.config.BootstrapNodes = []string{"https://jp1.example", seed}
	optedOut, err := r.Plan(t.Context(), relayprofile.Plan(nil).WithoutCommunity(), "")
	if err != nil || len(optedOut.Relays) != 1 || optedOut.Relays[0].Community != nil || optedOut.Discovery != nil {
		t.Fatalf("opt out = %+v, %v", optedOut.Plan, err)
	}
	defer optedOut.ReleaseAuthorization()
	selection, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil || len(selection.Relays) != 1 || selection.Discovery == nil {
		t.Fatalf("startup plan = %+v, %v", selection.Plan, err)
	}
	defer selection.ReleaseAuthorization()
	var capability link.Link
	selection.PublishRelayHints(&capability, []string{seed})
	if len(capability.Relays) != 0 {
		t.Fatal("unverified seed in link")
	}
	c, verified := selection.Discovery.Resolve(t.Context())
	relay := selection.Discovery.Resolved(seed)
	if !verified || c.URL != seed || relay == nil || relay.Registration.Authorization != nil || !relay.Registration.Community.Ready.Load() {
		t.Fatalf("cold seed did not independently qualify as a relay: %+v", c)
	}
	selection.PublishRelayHints(&capability, []string{seed})
	if len(capability.Relays) != 1 || capability.Relays[0] != seed {
		t.Fatalf("community-only hints = %v", capability.Relays)
	}
}

func TestDrainingDirectoryBootstrapsReferredRelayBeforeSlowSeedFinishes(t *testing.T) {
	r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, "draining"))
	relay, gossip := coldCommunityRelay(t, r)
	slowStarted := make(chan struct{})
	release := make(chan struct{})
	slow := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		close(slowStarted)
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))
	defer slow.Close()
	referrer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/discovery/v1/peers" {
			http.NotFound(w, req)
			return
		}
		select {
		case <-slowStarted:
			_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
		case <-req.Context().Done():
		}
	}))
	defer referrer.Close()
	defer close(release)
	r.config.BootstrapNodes = []string{communityTestOrigin(referrer), communityTestOrigin(slow)}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	selection, err := r.Plan(ctx, relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	defer selection.ReleaseAuthorization()
	if len(selection.Relays) != 1 || selection.Relays[0].PublicURL != relay {
		t.Fatalf("first share must use the referred relay: %+v", selection.Plan)
	}
	route := selection.Relays[0].Community
	if route == nil || !route.Ready.Load() {
		t.Fatal("bootstrap returned before the referred relay passed live verification")
	}
	if _, err := route.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredRelayKeepsColdCommunityFallbackWithDrainingDirectory(t *testing.T) {
	r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, "draining"))
	seed, _ := coldCommunityRelay(t, r)
	r.config.BootstrapNodes = []string{seed}
	own := []relayprofile.Candidate{{PublicURL: "https://own.example"}}
	selection, err := r.Plan(t.Context(), relayprofile.Plan(own), "")
	if err != nil {
		t.Fatal(err)
	}
	defer selection.ReleaseAuthorization()
	if len(selection.Relays) != 1 || selection.Relays[0].PublicURL != own[0].PublicURL || selection.Discovery == nil {
		t.Fatalf("configured relay lost its community fallback: %+v", selection.Plan)
	}
	if c, ok := selection.Discovery.Resolve(t.Context()); !ok || c.URL != seed {
		t.Fatalf("cold fallback did not resolve alongside configured registration: %+v", c)
	}
}

func TestObserverRecordsCommunityDialOriginForbiddenWithoutPoisoningHealthOrOtherOrigins(t *testing.T) {
	r := fixtureRuntime(t)
	now := r.now()
	r.directory.Close()
	r.directory = nil

	source := &monitorSource{}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
		Source:   source,
		Debounce: time.Millisecond,
		Interval: time.Hour,
		Now:      func() time.Time { return now },
	})
	defer watcher.Close()
	r.watcher = watcher
	_, _, _ = r.watcher.Step(t.Context())

	var gossip, live json.RawMessage
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/discovery/v1/peers":
			_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
		case "/.well-known/windshare":
			_, _ = w.Write(live)
		case "/v2/ws":
			ws, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			_ = ws.CloseNow()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	seed := "https://warm-peer.example.com:" + port
	identity := "wss://warm-peer.example.com:" + port + "/v2/ws"
	gossip = makeCommunityPeerEnvelope(t, 92, identity, "warm-peer.example.com", serviceauthority.GossipDomain, now, 24*time.Hour, true)
	live = makeCommunityPeerEnvelope(t, 92, identity, "warm-peer.example.com", serviceauthority.DescriptorDomain, now, 5*time.Minute, true)

	local := netip.MustParseAddr("127.0.0.1")
	r.community = community.New("", publicdial.Policy{
		Permit:          func(a netip.Addr) bool { return a == local },
		Lookup:          func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{local}, nil },
		TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
	}.CommunityClient(), func() time.Time { return now }, diagnostics.Sink{})
	r.config.BootstrapNodes = []string{seed}

	const altFrontend = "https://alt.example"
	scopeDefault := r.scope(r.config.LinkHost)
	scopeAlt := r.scope(altFrontend)
	r.community.Refresh(t.Context(), scopeDefault, r.seeds(relayconfig.Config{}))
	if peers := r.community.Candidates(scopeDefault); len(peers) != 1 || !peers[0].Verified {
		t.Fatalf("expected warm peer before dial 403: %+v", peers)
	}
	if stun := r.community.STUN(scopeDefault.Generation); len(stun) != 1 {
		t.Fatalf("expected verified STUN before dial 403: %+v", stun)
	}

	selection, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil || len(selection.Plan.Network) != 1 {
		t.Fatalf("Plan = (%+v, %v)", selection.Plan, err)
	}
	peerURL := selection.Plan.Network[0].URL
	observe := r.Observer(selection, diagnostics.Sink{})

	observe(peerURL, relayset.Attempt{State: relayset.AttemptStarted})
	observe(peerURL, relayset.Attempt{
		State:    relayset.AttemptFailed,
		Terminal: true,
		Failure:  &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{StatusCode: http.StatusForbidden}},
	})

	if facts := r.health.Snapshot(r.generation(), now); len(facts) != 0 {
		t.Fatalf("community dial 403 poisoned global nodeHealth: %+v", facts)
	}
	if peers := r.community.Candidates(scopeDefault); len(peers) != 0 {
		t.Fatalf("default origin candidate survived dial 403: %+v", peers)
	}
	if peers := r.community.Candidates(scopeAlt); len(peers) != 1 || peers[0].ProbeFailed {
		t.Fatalf("alternate origin candidate poisoned by default origin dial 403: %+v", peers)
	}
	if stun := r.community.STUN(scopeDefault.Generation); len(stun) != 1 {
		t.Fatalf("dial 403 hid origin-independent STUN: %+v", stun)
	}

	// A stale 403 callback started under generation 1 must not poison generation 2.
	observeStale := r.Observer(selection, diagnostics.Sink{})
	observeStale(peerURL, relayset.Attempt{State: relayset.AttemptStarted})
	source.state.ResumeSequence++
	now = now.Add(time.Millisecond)
	_, _, _ = r.watcher.Step(t.Context())
	now = now.Add(time.Millisecond)
	_, _, _ = r.watcher.Step(t.Context())
	if r.generation() != 2 {
		t.Fatalf("generation = %d, want 2", r.generation())
	}
	observeStale(peerURL, relayset.Attempt{
		State:   relayset.AttemptFailed,
		Failure: &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{StatusCode: http.StatusForbidden}},
	})
	scopeGen2 := r.scope(r.config.LinkHost)
	if peers := r.community.Candidates(scopeGen2); len(peers) != 1 || peers[0].ProbeFailed {
		t.Fatalf("stale generation dial 403 poisoned generation 2: %+v", peers)
	}
}
