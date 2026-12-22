package peerset

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestExplorationUsesOneAttemptAndLeavesRecoveryBudgetUntouched(t *testing.T) {
	clock := newClock()
	owner, _ := newTestPeerSet(t, Config{Clock: clock})
	before := owner.config.Budget.attempts
	calls := make(chan v2signal.Binding, 2)
	path, err := owner.Open(t.Context(), PathConfig{Demand: ContentDemand, Purpose: v2signal.ThroughputExploration, Content: newTestLaneOwner(),
		Start: func(_ context.Context, binding v2signal.Binding) (Attempt, error) {
			calls <- binding
			return nil, errors.New("optional unavailable")
		}})
	if err != nil {
		t.Fatal(err)
	}
	binding := receive(t, calls)
	if binding.Purpose != v2signal.ThroughputExploration {
		t.Fatal("purpose lost")
	}
	receive(t, path.Done())
	if owner.config.Budget.attempts != before {
		t.Fatal("exploration consumed the shared recovery budget")
	}
	clock.advance(RefillWindow)
	select {
	case <-calls:
		t.Fatal("optional path retried")
	default:
	}
}

func TestPathUnavailableIsAggregatedBeforeEndingSession(t *testing.T) {
	owner, _ := newTestPeerSet(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &ReceiverSession{owner: owner, ctx: ctx, cancel: cancel}
	owner.paths[pathKey{}] = &Path{}
	s.pathFinished(Result{Cause: ErrWaveExhausted})
	if ctx.Err() != nil {
		t.Fatal("one path canceled another path's recovery")
	}
	s.pathFinished(Result{Scope: protocolsession.PeerFailureSessionTerminal, Cause: errors.New("authentication")})
	if ctx.Err() == nil {
		t.Fatal("authentication failure lost session meaning")
	}
}

func TestAutoRetainsSessionAfterLastDirectPathTerminates(t *testing.T) {
	for _, result := range []Result{{Cause: ErrWaveExhausted}, {Scope: protocolsession.PeerFailurePathTerminal, Cause: ErrPathTerminal}} {
		owner, _ := newTestPeerSet(t, Config{})
		ctx, cancel := context.WithCancel(t.Context())
		s := &ReceiverSession{owner: owner, ctx: ctx, cancel: cancel, turn: &turnManager{}}
		s.pathFinished(result)
		if ctx.Err() != nil {
			t.Fatal("direct failure canceled TURN and application lanes", result)
		}
		s.pathFinished(Result{Scope: protocolsession.PeerFailureSessionTerminal, Cause: errors.New("authentication")})
		if ctx.Err() == nil {
			t.Fatal("session authentication failure left the receiver active")
		}
		cancel()
	}
}

func TestExplorationAdmittedExitDistinguishesLaneLossFromLocalStop(t *testing.T) {
	admittedOutcome := runStubReceiverAttemptOutcome(t, false)
	if !admittedOutcome.Admitted() {
		t.Fatalf("stub admitted outcome = %+v, want Admitted", admittedOutcome)
	}

	t.Run("lane lost during supervision", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{71}
			lanes := newSupervisionLaneOwner(t, sessionID)
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 51, Epoch: 1}
			var starts atomic.Int32
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    ContentDemand,
				Purpose:   v2signal.ThroughputExploration,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					starts.Add(1)
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			<-path.Ready()
			lanes.lose(lane)
			<-path.Done()

			result := path.Result()
			if result.Stopped || result.Scope != "" || !errors.Is(result.Cause, errLaneLost) || !errors.Is(path.Err(), errLaneLost) {
				t.Fatalf("lane-lost exploration result = %+v (Err=%v), want Stopped=false Scope=\"\" Cause=errLaneLost", result, path.Err())
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("exploration starts = %d, want 1", got)
			}
		})
	})

	t.Run("lane already lost before supervision begins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{72}
			lanes := newSupervisionLaneOwner(t, sessionID)
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 52, Epoch: 1}
			var starts atomic.Int32
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    ContentDemand,
				Purpose:   v2signal.ThroughputExploration,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					starts.Add(1)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			<-path.Done()

			result := path.Result()
			if result.Stopped || result.Scope != "" || !errors.Is(result.Cause, errLaneLost) || !errors.Is(path.Err(), errLaneLost) {
				t.Fatalf("early lane-lost exploration result = %+v (Err=%v), want Stopped=false Scope=\"\" Cause=errLaneLost", result, path.Err())
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("exploration starts = %d, want 1", got)
			}
		})
	})

	t.Run("local stop stays stopped with nil cause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sessionID := protocolsession.ProtocolSessionID{73}
			lanes := newSupervisionLaneOwner(t, sessionID)
			owner, err := newTestPeerSet(t, Config{})
			if err != nil {
				t.Fatal(err)
			}
			lane := session.LaneIdentity{ID: 53, Epoch: 1}
			path, err := owner.Open(t.Context(), PathConfig{
				SessionID: sessionID,
				Demand:    ContentDemand,
				Purpose:   v2signal.ThroughputExploration,
				Content:   lanes,
				Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
					lanes.attach(lane)
					attempt := newSelfExitingAttempt(lane, admittedOutcome)
					_ = attempt.Close()
					return attempt, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			<-path.Ready()
			if err := path.SetDemand(NoDemand); err != nil {
				t.Fatal(err)
			}
			<-path.Done()

			result := path.Result()
			if !result.Stopped || result.Scope != "" || result.Cause != nil || path.Err() != nil {
				t.Fatalf("locally stopped exploration result = %+v (Err=%v), want Stopped=true Scope=\"\" Cause=nil", result, path.Err())
			}
		})
	})
}

func TestExplorationDoesNotRestartOnLocalNetworkChangeUnderContinuousPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner, err := newTestPeerSet(t, Config{})
		if err != nil {
			t.Fatal(err)
		}
		before := owner.config.Budget.attempts
		var starts atomic.Int32
		started := make(chan struct{}, 1)
		path, err := owner.Open(t.Context(), PathConfig{
			Demand:     ContentDemand,
			Purpose:    v2signal.ThroughputExploration,
			WavePolicy: WaveRetryContinuous,
			Content:    newTestLaneOwner(),
			Start: func(_ context.Context, _ v2signal.Binding) (Attempt, error) {
				starts.Add(1)
				attempt := newAttempt()
				select {
				case started <- struct{}{}:
				default:
				}
				return attempt, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		<-started
		synctest.Wait()

		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged: true,
			NetworkGenerationID: 2,
		})
		<-path.Done()

		if got := starts.Load(); got != 1 {
			t.Fatalf("exploration starts after local network switch = %d, want 1", got)
		}
		if owner.config.Budget.attempts != before {
			t.Fatalf("exploration modified shared budget: got %v, want %v", owner.config.Budget.attempts, before)
		}
		if !errors.Is(path.Err(), errNetworkGenerationReplaced) {
			t.Fatalf("exploration err = %v, want %v", path.Err(), errNetworkGenerationReplaced)
		}
	})
}
