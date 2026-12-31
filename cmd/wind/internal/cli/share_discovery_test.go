package cli

import (
	"context"
	"errors"
	"iter"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/connectivity/relayplan"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/transport/relayv2"
)

const (
	officialRelay   = "https://official.example"
	communityRelay  = "https://community.example"
	rejectedStandby = "https://rejected.example"
)

func TestShareAuthorizationWaitsForCurrentCommunityRound(t *testing.T) {
	for _, outcome := range []string{"verified", "throttled", "standby refused", "exhausted", "stopped"} {
		t.Run(outcome, func(t *testing.T) {
			source := filesystem.ShareSource([]string{t.TempDir()})
			synctest.Test(t, func(t *testing.T) {
				round := communityRound{proofs: make(chan relayplan.Candidate, 1)}
				if outcome == "throttled" || outcome == "standby refused" {
					round.peer = &retryingPeer{ready: make(chan struct{})}
				}
				if outcome == "standby refused" {
					round.refused = make(chan struct{})
				}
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
				case "verified", "throttled", "standby refused":
					round.proofs <- relayplan.Candidate{URL: communityRelay, Identity: communityRelay, Source: relayplan.Community, Verified: true}
					if round.peer != nil {
						synctest.Wait()
						round.peer.retryThenPublish(t, task)
					}
					if round.refused != nil {
						select {
						case <-round.refused:
						default:
							t.Fatal("standby was never attempted alongside the first peer's retry")
						}
					}
				case "exhausted":
					close(round.proofs)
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
				if !required && (!slices.Equal(ready.InitialAdmissions, []string{communityRelay}) ||
					!slices.Contains(ready.Capability.Relays, communityRelay)) {
					t.Fatalf("admitted=%v link relays=%v", ready.InitialAdmissions, ready.Capability.Relays)
				}
			})
		})
	}
}

type communityRound struct {
	proofs     chan relayplan.Candidate
	refused    chan struct{}
	peer       *retryingPeer
	admissions *relayset.NetworkAdmissions
}

func (round communityRound) standbys(ctx context.Context) iter.Seq[[]relayplan.Candidate] {
	return func(yield func([]relayplan.Candidate) bool) {
		if !yield(nil) {
			return
		}
		select {
		case <-ctx.Done():
		case peer, ok := <-round.proofs:
			if ok {
				round.admissions.BindCommunity(peer)
				peers := []relayplan.Candidate{peer}
				if round.refused != nil {
					standby := relayplan.Candidate{URL: rejectedStandby, Identity: rejectedStandby, Source: relayplan.Community, Verified: true}
					round.admissions.BindCommunity(standby)
					peers = append(peers, standby)
				}
				yield(peers)
			}
		}
	}
}

func (round communityRound) relays(ctx context.Context, _ []relayprofile.Registration) (engine.ShareRelays, error) {
	plan := relayplan.Plan{Network: []relayplan.Candidate{{URL: officialRelay, Source: relayplan.Official}}}
	round.admissions = relayset.NewNetworkAdmissions(plan, nil, func(id string) time.Time {
		if id == communityRelay && round.peer != nil {
			return round.peer.until
		}
		return time.Time{}
	})
	dial := func(_ context.Context, url string) (relayset.SenderEndpoint, error) {
		if url == rejectedStandby {
			close(round.refused)
			return nil, errors.New("registration refused")
		}
		if url == officialRelay {
			return startupEndpoint{relayset.RegistrationNeedsUserAuthorization}, nil
		}
		if round.peer != nil {
			return round.peer, nil
		}
		return startupEndpoint{relayset.RegistrationAvailable}, nil
	}
	sender, err := relayset.NewPlannedSender(ctx, plan, dial, &relayset.SenderStartup{
		Admissions: round.admissions, CommunityStandbys: round.standbys,
	})
	if err != nil {
		return nil, err
	}
	return startupRelays{sender}, nil
}

type retryingPeer struct {
	startupEndpoint
	report func(relayset.RegistrationUpdate)
	until  time.Time
	ready  chan struct{}
}

func (p *retryingPeer) ObserveRegistration(report func(relayset.RegistrationUpdate)) {
	p.report = report
}

func (p *retryingPeer) WaitReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.ready:
		return nil
	}
}

func (p *retryingPeer) retryThenPublish(t *testing.T, task *engine.ShareTask) {
	t.Helper()
	check := func(want time.Time) {
		t.Helper()
		synctest.Wait()
		s := task.Snapshot()
		if s.State != engine.TaskRunning || s.Startup != engine.ShareAuthorizationOptional ||
			s.Authorization == nil || !s.StartupRetryAt.Equal(want) {
			t.Fatalf("expected login alongside retry %v, got %+v", want, s)
		}
	}
	check(time.Time{})
	for range 5 {
		const delay = 30 * time.Second
		p.until = time.Now().Add(delay)
		p.report(relayset.RegistrationUpdate{State: relayset.RegistrationRetryAfter, RetryAt: p.until})
		check(p.until)
		time.Sleep(delay)
		p.report(relayset.RegistrationUpdate{State: relayset.RegistrationPending})
		check(time.Time{})
	}
	p.report(relayset.RegistrationUpdate{State: relayset.RegistrationAvailable})
	close(p.ready)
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
