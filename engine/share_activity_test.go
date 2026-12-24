package engine

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

type firstReadyRelays struct {
	facadeRelays
	url string
}

func (r *firstReadyRelays) ReadyRelayURL() string { return r.url }

func TestDirectoryOnlyShareIdleLimitFollowsOfficialDelivery(t *testing.T) {
	const official = "https://official.example"
	const own = "https://own.example"
	for _, first := range []string{official, own} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				roots, signed := signedCanaryDirectory(t, time.Now(), []string{official}, "https://canary.example")
				var source relayprofile.AuthorizationSource
				app := newTestEngine(t, Config{
					Network: &networkconfig.Config{Directory: networkdirectory.Config{
						Network: "test", Roots: roots, Embedded: signed, RefreshMode: networkdirectory.RefreshManual,
					}},
					Share: ShareDependencies{
						Peers: func() (SharePeers, error) { return &facadePeers{}, nil },
						Prepare: func(context.Context, liveshare.SenderConfig) (PreparedShare, error) {
							return &preparedFacadeShare{}, nil
						},
						Relays: func(_ context.Context, candidates []ShareRelayCandidate) (ShareRelays, error) {
							for _, candidate := range candidates {
								if candidate.PublicURL == official {
									source = candidate.Authorization
								}
							}
							if source == nil {
								return nil, errors.New("missing official authorization source")
							}
							if first == official {
								source.ReserveRegistrationAuthorization().Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
							}
							return &firstReadyRelays{url: first}, nil
						},
						PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
					},
				})
				app.networkState.Close()
				intent := relayprofile.Plan(nil)
				if first == own {
					intent = relayprofile.Plan([]relayprofile.Candidate{{PublicURL: own}})
				}
				current, err := app.StartShare(t.Context(), ShareRequest{RelayIntent: intent, IdlePolicy: DesktopShareIdlePolicy()})
				if err != nil {
					t.Fatal(err)
				}
				defer current.StopShare()
				if _, err := current.Ready(t.Context()); err != nil {
					t.Fatal(err)
				}
				published := time.Now()
				if first == own {
					source.ReserveRegistrationAuthorization().Reservation.Finish(serviceauthority.RegistrationNotSent)
					time.Sleep(time.Hour)
					if got := current.IdleStatus(); got != (ShareIdleStatus{Timeout: 6 * time.Hour}) {
						t.Fatalf("unreached official relay shortened share: %+v", got)
					}
					source.ReserveRegistrationAuthorization().Reservation.Finish(serviceauthority.RegistrationMayHaveBeenSent)
					synctest.Wait()
				}
				if got := current.IdleStatus(); got != (ShareIdleStatus{Timeout: 2 * time.Hour}) {
					t.Fatalf("anonymous official share: %+v", got)
				}
				// Late admission must keep the original publication time.
				time.Sleep(2*time.Hour - time.Since(published))
				synctest.Wait()
				if current.State() == TaskRunning {
					t.Fatal("anonymous admission restarted the idle clock")
				}
				if result, err := current.Wait(t.Context()); err != nil || result.StopReason != ShareIdleExpired {
					t.Fatalf("stop reason = %v, error = %v", result.StopReason, err)
				}
			})
		})
	}
}

type activitySource struct {
	preparedFacadeShare
	access sendersession.AccessActivity
}

func (p *activitySource) NewRuntimeFactory(config liveshare.RuntimeFactoryConfig) (ShareSessionFactory, error) {
	p.access = config.AccessActivity
	return p.preparedFacadeShare.NewRuntimeFactory(config)
}

func TestIdleSharesRetainTaskOwnershipWithoutRefreshDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var source *activitySource
		app := newTestEngine(t, Config{
			Network: &networkconfig.Config{},
			Share: ShareDependencies{
				Peers: func() (SharePeers, error) { return &facadePeers{}, nil },
				Prepare: func(context.Context, liveshare.SenderConfig) (PreparedShare, error) {
					return source, nil
				},
				Relays:      func(context.Context, []ShareRelayCandidate) (ShareRelays, error) { return &facadeRelays{}, nil },
				PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
			},
		})
		// Demand must be independent of network change notifications. Stop
		// the OS poller before advancing hours of virtual time.
		app.networkState.Close()
		checkDemand := func(want int) {
			t.Helper()
			synctest.Wait()
			app.mu.Lock()
			defer app.mu.Unlock()
			if app.refreshUsers != want {
				t.Fatalf("tasks requesting frequent refresh = %d, want %d", app.refreshUsers, want)
			}
		}
		publish := func() (*ShareTask, sendersession.AccessActivity) {
			t.Helper()
			source = &activitySource{}
			current, err := app.StartShare(t.Context(), ShareRequest{RelayIntent: relayprofile.UseExplicit(
				[]relayprofile.Candidate{{PublicURL: "https://relay.example"}})})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := current.Ready(t.Context()); err != nil || source.access == nil {
				t.Fatalf("ready error = %v, access = %T", err, source.access)
			}
			return current, source.access
		}
		first, a := publish()
		second, b := publish()
		checkDemand(2)
		a.BeginRequest()
		time.Sleep(3 * time.Hour)
		checkDemand(1)
		a.EndRequest()
		first.StopShare()
		<-first.Done()
		checkDemand(0)
		if b.BeginRequest() {
			b.EndRootPreload(true)
		}
		checkDemand(1)
		time.Sleep(3 * time.Hour)
		checkDemand(0)
		if second.State() != TaskRunning {
			t.Fatal("idle share left the running state")
		}
		if err := app.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		result, err := second.Wait(t.Context())
		if err != nil || result.StopReason != ApplicationClosed {
			t.Fatalf("close did not join idle share: result=%+v err=%v", result, err)
		}
		checkDemand(0)
	})
}
