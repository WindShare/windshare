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
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var pulls, attempts atomic.Int32
			seed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				pulls.Add(1)
				select {
				case <-release:
					if tc.outcome == emptySeed {
						_ = json.NewEncoder(w).Encode([]json.RawMessage{})
						return
					}
					_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
				case <-req.Context().Done():
				}
			}))
			t.Cleanup(seed.Close)
			defer unblock()
			r.config.BootstrapNodes = []string{first, communityTestOrigin(seed)}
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
				afterEmptyStandbySnapshot(startup, unblock)
			}
			refused := errors.New("first registration refused")
			set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(ctx context.Context, url string) (relayset.SenderEndpoint, error) {
				switch url {
				case first:
					if tc.beforeRefusal {
						verified := r.community.RelayVerified()
						unblock()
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
				if !errors.Is(err, refused) || attempts.Load() != 0 || pulls.Load() != 1 || client.checks.Load() != 1 {
					t.Fatalf("exhaustion: attempts=%d pulls=%d checks=%d err=%v", attempts.Load(), pulls.Load(), client.checks.Load(), err)
				}
				return
			}
			if err != nil || set.ReadyRelayURL() != want || attempts.Load() != count || pulls.Load() > 1 || client.checks.Load() != 1+count {
				t.Fatalf("ready=%q want=%q standby attempts=%d seed pulls=%d checks=%d err=%v", set.ReadyRelayURL(), want, attempts.Load(), pulls.Load(), client.checks.Load(), err)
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
