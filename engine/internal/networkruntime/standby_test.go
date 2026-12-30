package networkruntime

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/publicdial"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
)

func afterEmptyStandbySnapshot(startup *relayset.SenderStartup, release func()) {
	standbys := startup.CommunityStandbys
	startup.CommunityStandbys = func(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
		return func(yield func([]relayplan.Candidate) bool) {
			for peers := range standbys(ctx) {
				if !yield(peers) {
					return
				}
				// The sender must see an empty reserve before the next result arrives.
				if len(peers) == 0 {
					release()
				}
			}
		}
	}
}

type countedChecks struct {
	*publicdial.CommunityClient
	checks atomic.Int32
}

func (c *countedChecks) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	c.checks.Add(1)
	return c.CommunityClient.DoObserved(req)
}

type delayedSeed struct {
	origin  string
	started chan struct{}
	unblock func()
	pulls   atomic.Int32
}

func newDelayedSeed(t *testing.T, peers []json.RawMessage) *delayedSeed {
	t.Helper()
	release := make(chan struct{})
	seed := &delayedSeed{started: make(chan struct{}), unblock: sync.OnceFunc(func() { close(release) })}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if seed.pulls.Add(1) == 1 {
			close(seed.started)
		}
		select {
		case <-release:
			_ = json.NewEncoder(w).Encode(peers)
		case <-req.Context().Done():
		}
	}))
	seed.origin = communityTestOrigin(srv)
	t.Cleanup(srv.Close)
	t.Cleanup(seed.unblock)
	return seed
}

func TestOfficialStartupUsesInFlightCommunityRefresh(t *testing.T) {
	for _, outcome := range []string{"verified before refusal", "verified after refusal", "empty refresh", "official ready"} {
		t.Run(outcome, func(t *testing.T) {
			r := fixtureRuntime(t)
			srv, gossip := communityRelayServer(t, r.now(), 92)
			peer := communityTestOrigin(srv)
			client := &countedChecks{CommunityClient: localCommunityClient(srv)}
			r.community = community.New("", client, r.now, diagnostics.Sink{})
			peers := []json.RawMessage{gossip}
			if outcome == "empty refresh" {
				peers = peers[:0]
			}
			seed := newDelayedSeed(t, peers)
			refreshed := make(chan struct{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			// The directory can already be refreshing the pool even when there
			// are no unknown bootstrap addresses for this share to sample.
			go func() {
				defer close(refreshed)
				r.community.Refresh(ctx, r.scope(r.config.LinkHost), community.Seeds{Active: []string{seed.origin}})
			}()
			select {
			case <-seed.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			sel, err := r.Plan(ctx, relayprofile.Plan(nil), "")
			if err != nil {
				t.Fatal(err)
			}
			defer sel.ReleaseAuthorization()
			if len(sel.Plan.DiscoverySeeds) != 0 || len(sel.Plan.Network) != 1 || sel.Plan.Network[0].Source != relayplan.Official {
				t.Fatalf("expected only the official route: %+v", sel.Plan)
			}
			if outcome == "verified before refusal" {
				seed.unblock()
				<-refreshed
			}
			refused := errors.New("official registration refused")
			var attempts atomic.Int32
			admissions := relayset.NewNetworkAdmissions(sel.Plan, nil, r.ServerRetryAt)
			set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(_ context.Context, url string) (relayset.SenderEndpoint, error) {
				if url == peer {
					attempts.Add(1)
					if sel.Discovery.Resolved(url) == nil || admissions.Control(url) == nil {
						return nil, errors.New("missing community binding")
					}
				} else if outcome != "official ready" {
					return nil, refused
				}
				return startupEndpoint{relayset.RegistrationAvailable}, nil
			}, sel.SenderStartup(admissions, diagnostics.Sink{}))
			if err != nil {
				t.Fatal(err)
			}
			defer set.Cleanup(t.Context())
			set.ObserveStatus(func(status relayset.SenderStatus) {
				if status.Availability.Terminal > 0 {
					seed.unblock()
				}
			})
			err = set.WaitReady(ctx)
			var hints link.Link
			sel.PublishRelayHints(&hints, set.FreezeRegistrations(nil).Candidates)
			seed.unblock()
			<-refreshed
			if seed.pulls.Load() != 1 {
				t.Fatalf("seed pulls=%d", seed.pulls.Load())
			}
			if outcome == "empty refresh" {
				if !errors.Is(err, refused) || attempts.Load() != 0 || client.checks.Load() != 0 {
					t.Fatalf("empty refresh: attempts=%d checks=%d err=%v", attempts.Load(), client.checks.Load(), err)
				}
				return
			}
			want, count := peer, int32(1)
			if outcome == "official ready" {
				want, count = sel.Plan.Network[0].URL, 0
			}
			if err != nil || set.ReadyRelayURL() != want || client.checks.Load() != 1 || attempts.Load() != count ||
				slices.Contains(hints.Relays, peer) != (want == peer) {
				t.Fatalf("winner=%q checks=%d attempts=%d hints=%v err=%v", set.ReadyRelayURL(), client.checks.Load(), attempts.Load(), hints, err)
			}
		})
	}
}

func TestSecondSeedDuringCommunityRegistration(t *testing.T) {
	const (
		refuse = iota
		deferRegistration
		publish
		emptySeed
	)
	for _, tc := range []struct {
		name, directory string
		beforeRefusal   bool
		outcome         int
	}{
		{"verified before refusal", "draining", true, refuse},
		{"still discovering after refusal", "draining", false, refuse},
		{"registration deferred", "draining", false, deferRegistration},
		{"foreground discovery", "valid", false, refuse},
		{"publish without waiting", "draining", false, publish},
		{"foreground success", "valid", false, publish},
		{"no more candidates", "draining", false, emptySeed},
		{"foreground exhausted", "valid", false, emptySeed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, tc.directory))
			a, _ := communityRelayServer(t, r.now(), 92)
			first := communityTestOrigin(a)
			client := &countedChecks{CommunityClient: localCommunityClient(a)}
			r.community = community.New("", client, r.now, diagnostics.Sink{})
			server, gossip := communityRelayServer(t, r.now(), 93)
			second := communityTestOrigin(server)
			peers := []json.RawMessage{gossip}
			if tc.outcome == emptySeed {
				peers = peers[:0]
			}
			seed := newDelayedSeed(t, peers)
			var attempts atomic.Int32
			r.config.BootstrapNodes = []string{first, seed.origin}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sel, err := r.Plan(ctx, relayprofile.Plan(nil), "")
			if err != nil {
				t.Fatal(err)
			}
			defer sel.ReleaseAuthorization()
			admissions := relayset.NewNetworkAdmissions(sel.Plan, nil, r.ServerRetryAt)
			startup := sel.SenderStartup(admissions, diagnostics.Sink{})
			if !tc.beforeRefusal && tc.outcome != publish && startup.CommunityStandbys != nil {
				afterEmptyStandbySnapshot(startup, seed.unblock)
			}
			refused := errors.New("first registration refused")
			set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(ctx context.Context, url string) (relayset.SenderEndpoint, error) {
				switch url {
				case first:
					if tc.beforeRefusal {
						verified := r.community.RelayVerified()
						seed.unblock()
						select {
						case <-verified:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					switch tc.outcome {
					case publish:
						return startupEndpoint{relayset.RegistrationAvailable}, nil
					case deferRegistration:
						return startupEndpoint{relayset.RegistrationDeferred}, nil
					}
					return nil, refused
				case second:
					attempts.Add(1)
					if sel.Discovery.Resolved(url) == nil || admissions.Control(url) == nil {
						return nil, errors.New("missing standby binding")
					}
					return startupEndpoint{relayset.RegistrationAvailable}, nil
				default:
					return nil, errors.New("official registration unavailable")
				}
			}, startup)
			if err != nil {
				t.Fatal(err)
			}
			defer set.Cleanup(t.Context())
			want, count := second, int32(1)
			if tc.outcome == publish {
				want, count = first, 0
			}
			err = set.WaitReady(ctx)
			if tc.outcome == emptySeed {
				if !errors.Is(err, refused) || attempts.Load() != 0 || seed.pulls.Load() != 1 || client.checks.Load() != 1 {
					t.Fatalf("exhaustion: attempts=%d pulls=%d checks=%d err=%v", attempts.Load(), seed.pulls.Load(), client.checks.Load(), err)
				}
				return
			}
			if err != nil || set.ReadyRelayURL() != want || attempts.Load() != count || seed.pulls.Load() > 1 || client.checks.Load() != 1+count {
				t.Fatalf("ready=%q want=%q standby attempts=%d seed pulls=%d checks=%d err=%v", set.ReadyRelayURL(), want, attempts.Load(), seed.pulls.Load(), client.checks.Load(), err)
			}
		})
	}
}

type staggeredChecks struct {
	*publicdial.CommunityClient
	second           string
	started, release chan struct{}
	failure          error
	checks           atomic.Int32
}

func (g *staggeredChecks) DoObserved(req *http.Request) (*http.Response, publicdial.Peer, error) {
	// Both checks must be running before the first proof wins discovery.
	g.checks.Add(1)
	wait := g.started
	if "https://"+req.URL.Host == g.second {
		close(g.started)
		wait = g.release
	}
	select {
	case <-req.Context().Done():
		return nil, publicdial.Peer{}, req.Context().Err()
	case <-wait:
	}
	if wait == g.release && g.failure != nil {
		return nil, publicdial.Peer{}, g.failure
	}
	return g.CommunityClient.DoObserved(req)
}

func TestLateCommunityVerificationDuringStartup(t *testing.T) {
	for _, outcome := range []string{"deferred", "refused", "both fail"} {
		t.Run(outcome, func(t *testing.T) {
			r := fixtureRuntime(t)
			a, first := communityRelayServer(t, r.now(), 92)
			b, second := communityRelayServer(t, r.now(), 93)
			seed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_ = json.NewEncoder(w).Encode([]json.RawMessage{first, second})
			}))
			defer seed.Close()
			g := &staggeredChecks{CommunityClient: localCommunityClient(a), second: communityTestOrigin(b),
				started: make(chan struct{}), release: make(chan struct{})}
			if outcome == "both fail" {
				g.failure = errors.New("second verification failed")
			}
			r.community = community.New("", g, r.now, diagnostics.Sink{})
			r.config.BootstrapNodes = []string{communityTestOrigin(seed)}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			sel, err := r.Plan(ctx, relayprofile.Plan(nil), "")
			if err != nil {
				t.Fatal(err)
			}
			defer sel.ReleaseAuthorization()
			admissions := relayset.NewNetworkAdmissions(sel.Plan, nil, r.ServerRetryAt)
			startup := sel.SenderStartup(admissions, diagnostics.Sink{})
			afterEmptyStandbySnapshot(startup, sync.OnceFunc(func() { close(g.release) }))
			refusal := errors.New("first registration refused")
			var attempts atomic.Int32
			set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(ctx context.Context, url string) (relayset.SenderEndpoint, error) {
				switch url {
				case communityTestOrigin(a):
					if outcome == "deferred" {
						return startupEndpoint{relayset.RegistrationDeferred}, nil
					}
					return nil, refusal
				case g.second:
					attempts.Add(1)
					control := admissions.Control(url)
					if control == nil || sel.Discovery.Resolved(url) == nil {
						return nil, errors.New("missing standby binding")
					}
					permit, err := control.Begin(ctx, nil)
					if err != nil {
						return nil, err
					}
					defer permit.Release()
					if !permit.Admit() {
						return nil, errors.New("standby not admitted")
					}
					return startupEndpoint{relayset.RegistrationAvailable}, nil
				default:
					return nil, errors.New("official route unavailable")
				}
			}, startup)
			if err != nil {
				t.Fatal(err)
			}
			defer set.Cleanup(t.Context())
			err = set.WaitReady(ctx)
			if g.checks.Load() != 2 {
				t.Fatalf("verification calls=%d", g.checks.Load())
			}
			if g.failure != nil {
				if !errors.Is(err, refusal) || attempts.Load() != 0 {
					t.Fatalf("exhaustion: attempts=%d err=%v", attempts.Load(), err)
				}
				return
			}
			frozen := set.FreezeRegistrations(nil)
			var capability link.Link
			sel.PublishRelayHints(&capability, frozen.Candidates)
			if err != nil || attempts.Load() != 1 || set.ReadyRelayURL() != g.second ||
				!slices.Equal(frozen.Admitted, []string{g.second}) || !slices.Contains(capability.Relays, g.second) {
				t.Fatalf("attempts=%d err=%v registrations=%+v hints=%v", attempts.Load(), err, frozen, capability.Relays)
			}
		})
	}
}
