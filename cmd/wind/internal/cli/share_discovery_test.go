package cli

import (
	"context"
	"iter"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

const (
	officialRelay  = "https://official.example"
	communityRelay = "https://community.example"
)

func TestShareAuthorizationWaitsForCurrentCommunityRound(t *testing.T) {
	for _, outcome := range []string{"verified", "exhausted", "stopped"} {
		t.Run(outcome, func(t *testing.T) {
			source := filesystem.ShareSource([]string{t.TempDir()})
			synctest.Test(t, func(t *testing.T) {
				round := make(communityRound, 1)
				app, err := engine.New(engine.Config{Share: engine.ShareDependencies{
					PollNetwork: func(ctx context.Context, _ func()) { <-ctx.Done() },
					Relays:      round.relays,
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer app.Close(context.Background())
				// The engine needs both addresses for link projection. Only the
				// official route is initially registered by the injected sender.
				task, err := app.StartShare(t.Context(), engine.ShareRequest{
					Source:      source,
					RelayIntent: relayprofile.Plan([]relayprofile.Candidate{{PublicURL: officialRelay}, {PublicURL: communityRelay}}),
				})
				if err != nil {
					t.Fatal(err)
				}
				defer task.StopShare()

				var ready engine.ShareReady
				var required bool
				done := make(chan struct{})
				go func() {
					ready, err, required = awaitShareStartup(task, nil)
					close(done)
				}()
				synctest.Wait()
				snapshot := task.Snapshot()
				if snapshot.Startup != engine.ShareAuthorizationOptional || snapshot.Authorization == nil || snapshot.State != engine.TaskRunning {
					t.Fatalf("early authorization: startup=%v state=%v action=%v", snapshot.Startup, snapshot.State, snapshot.Authorization)
				}
				switch outcome {
				case "verified":
					round <- relayplan.Candidate{URL: communityRelay, Source: relayplan.Community, Verified: true}
				case "exhausted":
					close(round)
				case "stopped":
					task.StopShare()
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("startup did not resolve immediately after the round ended or the user stopped")
				}
				if outcome == "stopped" {
					result, waitErr := task.Wait(t.Context())
					if waitErr != nil || err == nil || required || result.StopReason != engine.ShareStopped {
						t.Fatalf("explicit stop: reason=%v required=%v startup=%v wait=%v", result.StopReason, required, err, waitErr)
					}
					return
				}
				if err != nil || required != (outcome == "exhausted") {
					t.Fatalf("required=%v error=%v", required, err)
				}
				if outcome == "verified" && (!slices.Equal(ready.InitialAdmissions, []string{communityRelay}) ||
					!slices.Contains(ready.Capability.Relays, communityRelay)) {
					t.Fatalf("admitted=%v link relays=%v", ready.InitialAdmissions, ready.Capability.Relays)
				}
			})
		})
	}
}

type communityRound chan relayplan.Candidate

func (round communityRound) standbys(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
	return func(yield func([]relayplan.Candidate) bool) {
		if !yield(nil) {
			return
		}
		select {
		case <-ctx.Done():
		case peer, ok := <-round:
			if ok {
				yield([]relayplan.Candidate{peer})
			}
		}
	}
}

func (round communityRound) relays(ctx context.Context, _ []relayprofile.Registration) (engine.ShareRelays, error) {
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: officialRelay, Source: relayplan.Official}}}
	dial := func(_ context.Context, url string) (relayset.SenderEndpoint, error) {
		if url == officialRelay {
			return startupEndpoint{relayset.RegistrationNeedsUserAuthorization}, nil
		}
		return startupEndpoint{relayset.RegistrationAvailable}, nil
	}
	sender, err := relayset.NewPlannedSender(ctx, plan, dial, &relayset.SenderStartup{CommunityStandbys: round.standbys})
	if err != nil {
		return nil, err
	}
	return startupRelays{sender}, nil
}

type startupRelays struct{ *relayset.Sender }

func (r startupRelays) Accept(ctx context.Context) (protocolsession.FrameChannel, error) {
	return r.Sender.Accept(ctx)
}

type startupEndpoint struct{ state relayset.RegistrationState }

func (e startupEndpoint) ObserveRegistration(report func(relayset.RegistrationUpdate)) {
	report(relayset.RegistrationUpdate{State: e.state})
}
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
