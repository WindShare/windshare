package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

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
