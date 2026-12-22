package peerset

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func TestLocalNetworkChangeRearmsRecovery(t *testing.T) {
	t.Run("during final wave attempt skips backoff and nextWave sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 6)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			// Interrupt the final attempt of the wave with a local network switch.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			// Must immediately start Wave 2 without arming the 3s afterAttempt
			// backoff or the 600s RefillWindow nextWave timer.
			select {
			case <-attempts:
			default:
				select {
				case timer := <-clock.timers:
					t.Fatalf("local network change during final attempt armed %s timer instead of starting next wave immediately", timer.duration)
				default:
					t.Fatal("local network change during final attempt did not start next wave immediately")
				}
			}
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() || path.consumeRestart() != nil {
				t.Fatal("fresh wave leaked stale connectivity hint or restart cause")
			}
		})
	})

	t.Run("during post-final-attempt backoff wakes nextWave", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 6)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			finalAttempt := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			_ = finalAttempt.Close()
			nextTimer(t, clock, time.Duration(AttemptsPerWave)*time.Second)
			synctest.Wait()

			// Local network switches while sleeping in the post-final-attempt backoff.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			select {
			case <-attempts:
			default:
				select {
				case timer := <-clock.timers:
					t.Fatalf("local network change during final backoff armed %s timer instead of waking nextWave", timer.duration)
				default:
					t.Fatal("local network change during final backoff did not wake nextWave")
				}
			}
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() || path.consumeRestart() != nil {
				t.Fatal("fresh wave leaked stale connectivity hint or restart cause")
			}
		})
	})

	t.Run("during earlier attempt skips retry backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()

			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()

			select {
			case <-attempts:
			default:
				select {
				case timer := <-clock.timers:
					t.Fatalf("local network change during attempt 1 armed %s backoff instead of retrying immediately", timer.duration)
				default:
					t.Fatal("local network change during attempt 1 did not retry immediately")
				}
			}
			nextTimer(t, clock, DefaultAttemptBudget)
		})
	})

	t.Run("does not bypass waitForBudget while retirement still wakes it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			path := &Path{
				owner:             owner,
				ctx:               t.Context(),
				demand:            ContentDemand,
				networkGeneration: 1,
				wake:              make(chan struct{}, 1),
				resourceChanges:   make(chan struct{}, 1),
			}

			waitDone := make(chan bool, 1)
			go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
			budgetTimer := nextTimer(t, clock, RefillWindow)
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})
			synctest.Wait()
			select {
			case <-waitDone:
				t.Fatal("local network change bypassed waitForBudget")
			default:
			}
			clock.advance(RefillWindow)
			budgetTimer.fire(clock.Now())
			if !receive(t, waitDone) {
				t.Fatal("waitForBudget did not complete after timer fired")
			}
			if !path.hasConnectivityHint() {
				t.Fatal("waitForBudget dropped local network change hint")
			}
			if cause := path.consumeRestart(); cause != nil {
				t.Fatalf("waitForBudget left stale restartCause: %v", cause)
			}

			// Retirement must still wake waitForBudget promptly.
			go func() { waitDone <- path.wait(RefillWindow, waitForBudget) }()
			nextTimer(t, clock, RefillWindow)
			path.handleNativeChange(t.Context(), nativepeer.Change{Retired: true})
			if !receive(t, waitDone) {
				t.Fatal("retirement did not wake waitForBudget")
			}
		})
	})
	t.Run("after admitted lane restart preserves deferred mapping opportunity for fresh wave", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(fakeNetwork{}, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			})
			defer native.Close(t.Context())
			attempts := make(chan *fakeAttempt, 4)
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Native:  native,
				Content: newTestLaneOwner(),
				Start: func(context.Context, v2signal.Binding) (Attempt, error) {
					a := newAttempt()
					attempts <- a
					return a, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			first := receive(t, attempts)
			first.admit()
			receive(t, path.Ready())

			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()

			// Restart the admitted lane via a local network switch.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged: true,
				NetworkGenerationID: 2,
			})

			receive(t, attempts)
			if path.deferred == nil {
				t.Fatal("fresh wave after admitted-lane local network restart prematurely consumed deferred mapping opportunity")
			}
		})
	})
}
