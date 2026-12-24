package networkruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine/internal/community"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

type startupEndpoint struct{ state relayset.RegistrationState }

func (e startupEndpoint) ObserveRegistration(f func(relayset.RegistrationState)) { f(e.state) }
func (e startupEndpoint) WaitReady(ctx context.Context) error {
	if e.state == relayset.RegistrationAvailable {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}
func (startupEndpoint) Accept(ctx context.Context) (*relayv2.Channel, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (startupEndpoint) Wake()                         {}
func (startupEndpoint) StopRecovery()                 {}
func (startupEndpoint) Cleanup(context.Context) error { return nil }

func TestCommunityDiscoveryAfterCachedRelayRefusesRegistration(t *testing.T) {
	for _, tc := range []struct {
		name, directory string
		intent          relayprofile.Intent
		lastResort      bool
	}{
		{"official", "valid", relayprofile.Plan(nil), false},
		{"configured", "draining", relayprofile.Plan([]relayprofile.Candidate{{PublicURL: "https://own.example"}}), false},
		{"community only", "draining", relayprofile.Plan(nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, tc.directory))
			other, _ := coldCommunityRelay(t, r)
			srv, _ := communityRelayServer(t, r.now(), 93)
			cached := communityTestOrigin(srv)
			r.config.BootstrapNodes = []string{cached, other}
			r.community.Refresh(ctx, r.scope(r.config.LinkHost), community.Seeds{Configured: []string{cached}})

			first, err := r.Plan(ctx, tc.intent, "")
			if err != nil {
				t.Fatal(err)
			}
			defer first.ReleaseAuthorization()
			if first.Discovery != nil || !first.communityVerified(cached) {
				t.Fatalf("healthy cached relay should supersede discovery: %+v", first.Plan)
			}
			observe := r.Observer(first, diagnostics.Sink{})
			observe(cached, relayset.Attempt{State: relayset.AttemptStarted})
			observe(cached, relayset.Attempt{State: relayset.AttemptFailed,
				Failure: &relayv2.WebSocketDialError{StatusCode: http.StatusServiceUnavailable}})

			next, err := r.Plan(ctx, tc.intent, "")
			if err != nil {
				t.Fatal(err)
			}
			defer next.ReleaseAuthorization()
			if next.Discovery == nil || !slices.Equal(next.Plan.DiscoverySeeds, []string{other}) {
				t.Fatalf("cooled relay blocked independent discovery: %+v", next.Plan)
			}
			if slices.Contains(next.Plan.Decision.Candidates, cached) != tc.lastResort {
				t.Fatalf("cooled relay should remain only as a last resort: %+v", next.Plan)
			}
			if tc.lastResort {
				// A concurrent registration can clear the soft cooldown after
				// planning. Discovery must still find a different relay.
				observe(cached, relayset.Attempt{State: relayset.AttemptStarted})
				observe(cached, relayset.Attempt{State: relayset.AttemptSucceeded})
			}
			admissions := relayset.NewNetworkAdmissions(next.Plan, nil, r.ServerRetryAt)
			set, err := relayset.NewPlannedSender(ctx, next.Plan, func(_ context.Context, url string) (relayset.SenderEndpoint, error) {
				if url != other {
					return nil, errors.New("known route unavailable")
				}
				return startupEndpoint{relayset.RegistrationAvailable}, nil
			}, next.SenderStartup(admissions, diagnostics.Sink{}))
			if err != nil {
				t.Fatal(err)
			}
			defer set.Cleanup(t.Context())
			if err := set.WaitReady(ctx); err != nil || set.ReadyRelayURL() != other {
				t.Fatalf("new relay did not take over: ready=%q err=%v", set.ReadyRelayURL(), err)
			}
		})
	}
}

func TestFirstShareRegistersReferredCommunityRelayDuringKnownRouteFailure(t *testing.T) {
	for _, name := range []string{"official retry", "official refused", "configured retry"} {
		t.Run(name, func(t *testing.T) {
			dir, intent := "valid", relayprofile.Plan(nil)
			if name == "configured retry" {
				dir = "draining"
				intent = relayprofile.Plan([]relayprofile.Candidate{{PublicURL: "https://own.example"}})
			}
			r := fixtureRuntimeWithDirectory(t, fixtureDirectoryEntry(t, dir))
			peer, gossip := coldCommunityRelay(t, r)
			started := make(chan struct{})
			referrer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/discovery/v1/peers" {
					t.Errorf("non-relaying seed probed at %s", req.URL.Path)
					http.NotFound(w, req)
					return
				}
				select {
				case <-started:
					_ = json.NewEncoder(w).Encode([]json.RawMessage{gossip})
				case <-req.Context().Done():
				}
			}))
			defer referrer.Close()
			seed := communityTestOrigin(referrer)
			r.config.BootstrapNodes = []string{seed}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sel, err := r.Plan(ctx, intent, "")
			if err != nil {
				t.Fatal(err)
			}
			defer sel.ReleaseAuthorization()
			observe := r.Observer(sel, diagnostics.Sink{})
			admissions := relayset.NewNetworkAdmissions(sel.Plan, nil, r.ServerRetryAt)
			set, err := relayset.NewPlannedSender(ctx, sel.Plan, func(ctx context.Context, url string) (relayset.SenderEndpoint, error) {
				switch url {
				case sel.Relays[0].PublicURL:
					close(started)
					if name == "official refused" {
						return nil, errors.New("registration refused")
					}
					return startupEndpoint{relayset.RegistrationRetrying}, nil
				case peer:
					relay := sel.Discovery.Resolved()
					if relay == nil || relay.Registration.Authorization != nil || relay.Registration.Community.Origin != r.config.LinkHost {
						return nil, errors.New("missing anonymous origin-scoped route")
					}
					control := admissions.Control(peer)
					if control == nil {
						return nil, errors.New("discovered peer bypassed admission")
					}
					permit, err := control.Begin(ctx)
					if err != nil {
						return nil, err
					}
					defer permit.Release()
					if !permit.Admit() {
						return nil, errors.New("community permit refused")
					}
					observe(peer, relayset.Attempt{State: relayset.AttemptStarted})
					observe(peer, relayset.Attempt{State: relayset.AttemptSucceeded})
					return startupEndpoint{relayset.RegistrationAvailable}, nil
				default:
					return nil, errors.New("unexpected registration at " + url)
				}
			}, sel.SenderStartup(admissions, diagnostics.Sink{}))
			if err != nil {
				t.Fatal(err)
			}
			defer set.Cleanup(t.Context())
			if err := set.WaitReady(ctx); err != nil || set.ReadyRelayURL() != peer {
				t.Fatalf("first share: ready=%q err=%v registrations=%+v", set.ReadyRelayURL(), err, set.Registrations())
			}
			snapshot := set.FreezeRegistrations(nil)
			var capability link.Link
			sel.PublishRelayHints(&capability, snapshot.Candidates)
			if !slices.Contains(capability.Relays, peer) || slices.Contains(capability.Relays, seed) || !slices.Equal(snapshot.Admitted, []string{peer}) {
				t.Fatalf("published hints=%v, registrations=%+v", capability.Relays, snapshot)
			}
			facts := r.health.Snapshot(r.generation(), r.now())
			if len(facts) != 1 || facts[0].Identity != sel.Discovery.Resolved().Candidate.Identity || !facts[0].Admitted {
				t.Fatalf("wrong endpoint in registration history: %+v", facts)
			}
		})
	}
}
