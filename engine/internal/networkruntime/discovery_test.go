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
