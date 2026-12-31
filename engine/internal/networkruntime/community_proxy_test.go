package networkruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

// The transport suite covers proxy and synthetic socket detection. Keep the
// real signed descriptor and Origin exchange here while varying admission.
type delegatedClient struct{ *publicdial.CommunityClient }

func (c delegatedClient) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	resp, _, err := c.CommunityClient.DoObserved(req)
	return resp, publicdial.Peer{Route: publicdial.ExplicitProxy}, err
}

func TestCommunityQuotaPromotesVerifiedBackupOnServerBackoff(t *testing.T) {
	t.Run("429 with Retry-After", func(t *testing.T) {
		checkCommunityBackup(t, http.StatusTooManyRequests, time.Minute)
	})
	t.Run("503 without Retry-After", func(t *testing.T) {
		checkCommunityBackup(t, http.StatusServiceUnavailable, 0)
	})
}

func sameSiteRuntime(t *testing.T) (*Runtime, []string) {
	t.Helper()
	r := fixtureRuntime(t)
	r.directory.Close()
	r.directory = nil
	now := r.now()
	var entries []json.RawMessage
	var ids []string
	var policy publicdial.Policy
	for i := range 3 {
		srv, gossip := communityRelayServer(t, now, byte(i+1))
		entries = append(entries, gossip)
		ids = append(ids, "wss://"+strings.TrimPrefix(communityTestOrigin(srv), "https://")+"/v2/ws")
		policy.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	}
	local := netip.MustParseAddr("127.0.0.1")
	policy.Permit = func(a netip.Addr) bool { return a == local }
	policy.Lookup = func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{local}, nil }
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := statefile.Write(t.Context(), filepath.Join(statefile.StateDirectory(path), "community-peers.json"), data); err != nil {
		t.Fatal(err)
	}
	r.community = community.New(path, delegatedClient{policy.CommunityClient()}, r.now, diagnostics.Sink{})
	return r, ids
}

func TestPublishedRouteSharesQuotaWithNewEgress(t *testing.T) {
	r, ids := sameSiteRuntime(t)
	now := r.now()
	source := &monitorSource{}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{
		Source: source, Debounce: time.Millisecond, Interval: time.Hour, Now: func() time.Time { return now },
	})
	defer watcher.Close()
	r.watcher = watcher
	step := func() {
		t.Helper()
		now = now.Add(time.Second)
		if _, _, err := watcher.Step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	plan := func() Selection {
		t.Helper()
		s, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.ReleaseAuthorization)
		return s
	}
	prepare := func(route relayprofile.Registration) relayprofile.ReserveSource {
		t.Helper()
		reserve, err := route.Community.Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return reserve
	}
	occupy := func(reserve relayprofile.ReserveSource) func() {
		t.Helper()
		slot := reserve()
		if slot.Release == nil {
			t.Fatal("expected a free source slot")
		}
		return slot.Release
	}
	step()
	if err := r.community.Verify(t.Context(), r.scope(r.config.LinkHost), ids[0]); err != nil {
		t.Fatal(err)
	}
	first := plan()
	resume := prepare(first.Relays[0])
	occupy(resume)()

	source.state.ResumeSequence++
	step()
	step()
	if r.generation() != 2 {
		t.Fatal("egress did not advance")
	}
	for _, id := range ids[1:] {
		if err := r.community.Verify(t.Context(), r.scope(r.config.LinkHost), id); err != nil {
			t.Fatal(err)
		}
	}
	second := plan()
	if len(second.Relays) != 2 || len(second.Standby) != 0 {
		t.Fatal(second.Plan)
	}
	releaseB := occupy(prepare(second.Relays[0]))
	defer occupy(prepare(second.Relays[1]))()

	// The old proof cannot earn a reserve slot on the new egress. Once
	// reverified, the same endpoint can rank anywhere in the next share.
	if err := r.community.Verify(t.Context(), r.scope(r.config.LinkHost), ids[0]); err != nil {
		t.Fatal(err)
	}
	third := plan()
	routes := slices.Concat(third.Relays, third.Standby)
	i := slices.IndexFunc(routes, func(reg relayprofile.Registration) bool { return reg.PublicURL == first.Relays[0].PublicURL })
	if i < 0 {
		t.Fatal("reverified route missing from new share")
	}
	fresh := prepare(routes[i])
	newWait, oldWait := fresh(), resume()
	if newWait.Release != nil || oldWait.Release != nil || newWait.Changed == nil || oldWait.Changed != newWait.Changed {
		t.Fatal("old and new routes did not share current egress capacity")
	}
	releaseB()
	defer occupy(resume)()
	defer occupy(fresh)()
}

func checkCommunityBackup(t *testing.T, status int, delay time.Duration) {
	r, ids := sameSiteRuntime(t)
	now := r.now()
	scope := r.scope(r.config.LinkHost)
	for _, id := range ids {
		if err := r.community.Verify(t.Context(), scope, id); err != nil {
			t.Fatalf("initial verification %s: %v", id, err)
		}
	}
	first, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	defer first.ReleaseAuthorization()
	if len(first.Plan.Network) != 2 || len(first.Plan.Standby) != 1 || !first.Plan.Standby[0].Verified {
		t.Fatal(first.Plan)
	}
	backup := first.Plan.Standby[0].Identity
	record := r.Observer(first, diagnostics.Sink{})
	var retryAt time.Time
	if delay > 0 {
		retryAt = now.Add(delay)
	}
	for _, c := range first.Plan.Network {
		record(c.URL, relayset.Attempt{State: relayset.AttemptStarted})
		record(c.URL, relayset.Attempt{State: relayset.AttemptFailed, Failure: &relayv2.WebSocketDialError{StatusCode: status}, ServerRetryAt: retryAt})
	}
	next, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
	if err != nil {
		t.Fatal(err)
	}
	defer next.ReleaseAuthorization()
	if got := next.Plan.UncooledCommunityCandidates(); len(got) != 1 || got[0].Identity != backup || !got[0].Verified || got[0].ProbeFailed {
		t.Fatalf("missing healthy standby: %+v", got)
	}
	if err := r.community.Verify(t.Context(), scope, backup); err != nil {
		t.Fatal(err)
	}
	if got := r.ServerRetryAt(first.Plan.Network[0].Identity); !got.Equal(retryAt) {
		t.Fatalf("server retry deadline %v, want %v", got, retryAt)
	}
}

func TestProxyBlockPreservesDirectoryDecision(t *testing.T) {
	auth := proxyroute.Rejection(http.StatusProxyAuthRequired)
	retry := time.Now().Add(time.Minute)
	directory := &networkdirectory.UnavailableError{
		Reason: networkdirectory.SnapshotUnavailable, RetryAt: retry,
		Cause: networkdirectory.MirrorFailures{auth, auth},
	}
	if got := directoryBlock(directory); got.Reason != ProxyAuth || !got.RetryAt.Equal(retry) || !errors.Is(got, auth) {
		t.Fatalf("directory-only path lost proxy rejection: %v", got)
	}
	if got := proxyBlock(auth, directory); got == nil || got.Reason != ProxyAuth || !got.RetryAt.Equal(retry) {
		t.Fatalf("lost proxy problem or retry deadline: %v", got)
	}
	directory.Cause = networkdirectory.MirrorFailures{auth, errors.New("direct mirror failed")}
	if got := directoryBlock(directory); got != directory {
		t.Fatalf("mixed mirror results masked: %v", got)
	}
	if got := proxyBlock(auth, directory); got != nil {
		t.Fatalf("mixed mirror failures blamed the proxy: %v", got)
	}
	directory.Reason = networkdirectory.TrustStateInvalid
	if got := proxyBlock(auth, directory); got != nil {
		t.Fatalf("trust state failure masked: %v", got)
	}
}

func TestProxyDialFailuresPreserveRelayHealth(t *testing.T) {
	var health nodeHealth
	start := time.Now()
	health.RecordAttempt("relay", 1, 1, start, relayset.Attempt{State: relayset.AttemptSucceeded})
	for i, problem := range []proxyroute.Problem{proxyroute.Configuration, proxyroute.Authentication, proxyroute.Certificate, proxyroute.Connection} {
		err := &relayv2.RegistrationNotSentError{Cause: &relayv2.WebSocketDialError{Cause: &proxyroute.Failure{Problem: problem}}}
		now := start.Add(time.Duration(i+1) * failureCountWindow)
		health.RecordAttempt("relay", 1, 1, now, relayset.Attempt{State: relayset.AttemptFailed, Failure: err})
		if got := health.Snapshot(1, now); len(got) != 1 || !got[0].Admitted || !got[0].At.Equal(start) || !got[0].CooldownUntil.IsZero() {
			t.Fatalf("proxy %v changed relay health: %+v", problem, got)
		}
	}
}

func TestCommunityOnlyShareReportsProxyFailure(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusProxyAuthRequired) }))
	defer proxy.Close()
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unverified proxy received a request")
	}))
	defer untrusted.Close()
	for _, tc := range []struct {
		name, address string
		reason        networkdirectory.BlockingReason
	}{
		{"authentication", proxy.URL, ProxyAuth},
		{"certificate", untrusted.URL, ProxyCertificate},
		{"configuration", "http://user:secret@proxy.example:invalid", ProxyConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, "draining"))
			r.config.BootstrapNodes = []string{"https://a.example", "https://b.example"}
			routes := publicdial.Routes{Proxy: proxyroute.Selector(func(k string) string {
				if k == "ALL_PROXY" {
					return tc.address
				}
				return ""
			})}
			r.community = community.New("", routes.CommunityClient(), r.now, diagnostics.Sink{})
			_, err := r.Plan(t.Context(), relayprofile.Plan(nil), "")
			blocked, ok := errors.AsType[*networkdirectory.UnavailableError](err)
			if !ok || blocked.Reason != tc.reason || strings.Contains(err.Error(), "secret") || proxyroute.ConnectFailure(err) == nil {
				t.Fatalf("wrong bootstrap error: %v", err)
			}
		})
	}
}
