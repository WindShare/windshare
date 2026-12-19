package relayset

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverRetriesWhileOtherRoutesOrDiscoveryStall(t *testing.T) {
	const a, b = "http://127.0.0.1:18090", "http://127.0.0.1:18091"
	const failureAt = 6 * time.Second
	for _, tc := range []struct {
		name                      string
		resolveAfter, serverDelay time.Duration
	}{
		{"active lookup", 0, 0},
		{"late relay stalls", time.Second, 0},
		{"server floor", time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := liveDiscoveryConfig(t, a, b)
				start := time.Now()
				var reads int
				var aDials, bDials []time.Duration
				done := make(chan struct{})
				cfg.Discovery = func() ([]string, *PendingDiscovery) {
					select {
					case <-done:
						return []string{b}, nil
					default:
					}
					return nil, &PendingDiscovery{Refresh: func(ctx context.Context, _ <-chan struct{}) error {
						reads++
						if tc.resolveAfter == 0 {
							<-ctx.Done()
							return ctx.Err()
						}
						time.Sleep(tc.resolveAfter)
						close(done)
						return nil
					}}
				}
				dial := cfg.Dial
				cfg.Dial = func(ctx context.Context, c relayv2.ReceiverConfig) (ReceiverConnection, error) {
					if c.RelayBaseURL == b {
						bDials = append(bDials, time.Since(start))
						<-ctx.Done()
						return nil, ctx.Err()
					}
					aDials = append(aDials, time.Since(start))
					if len(aDials) == 1 {
						time.Sleep(failureAt)
						return nil, &relayv2.RelayError{Code: v2.ErrorNotFound, RetryAfter: tc.serverDelay}
					}
					return dial(ctx, c)
				}
				recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Jitter: func(d time.Duration) time.Duration { return d }})
				if err != nil {
					t.Fatal(err)
				}
				set, err := recovery.Join(t.Context(), cfg)
				elapsed := time.Since(start)
				set.Close()
				want := failureAt + max(receiverRetryDelay, tc.serverDelay)
				var wantB []time.Duration
				if tc.resolveAfter > 0 {
					wantB = []time.Duration{tc.resolveAfter}
				}
				if err != nil || elapsed != want || reads != 1 || !slices.Equal(aDials, []time.Duration{0, want}) || !slices.Equal(bDials, wantB) {
					t.Fatalf("join=%v elapsed=%v A=%v B=%v reads=%d", err, elapsed, aDials, bDials, reads)
				}
			})
		})
	}
}

func TestReceiverInFlightDiscoveryStillAddsLaneAfterPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b = "http://127.0.0.1:18090", "http://127.0.0.1:18091"
		cfg := liveDiscoveryConfig(t, a, b)
		started, release, resolved := make(chan struct{}), make(chan struct{}), make(chan struct{})
		cfg.Discovery = func() ([]string, *PendingDiscovery) {
			select {
			case <-resolved:
				return []string{b}, nil
			default:
			}
			return nil, &PendingDiscovery{Refresh: func(ctx context.Context, ready <-chan struct{}) error {
				close(started)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
				select {
				case <-ready:
				default:
					t.Error("published session still requesting reads")
				}
				close(resolved)
				return nil
			}}
		}
		dial := cfg.Dial
		cfg.Dial = func(ctx context.Context, c relayv2.ReceiverConfig) (ReceiverConnection, error) {
			<-started
			return dial(ctx, c)
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set, err := recovery.Join(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close()
		rt, _, err := set.WaitReady(t.Context())
		if err != nil || rt.LaneSet().Len() != 1 {
			t.Fatal("first relay did not publish independently", err)
		}
		close(release)
		synctest.Wait()
		if n := rt.LaneSet().Len(); n != 2 {
			t.Fatalf("late relay lost, lanes=%d", n)
		}
	})
}

func TestReceiverRetryWindowKeepsUnresolvedHintsAndStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		cfg := receiverUnavailableConfig("https://one.example")
		var calls int
		cfg.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
			calls++
			return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
		}
		cfg.Discovery = func() ([]string, *PendingDiscovery) {
			return nil, &PendingDiscovery{Refresh: func(ctx context.Context, _ <-chan struct{}) error {
				<-ctx.Done()
				return ctx.Err()
			}}
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = recovery.Join(t.Context(), cfg)
		if !errors.Is(err, ErrReceiverUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, ErrReceiverShareStopped) || calls != 1 || time.Since(start) != ReceiverInitialWait {
			t.Fatalf("calls=%d elapsed=%s err=%v", calls, time.Since(start), err)
		}
	})
}

func TestReplacementReprobesStopDuringLongOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b = "http://127.0.0.1:18090", "http://127.0.0.1:18091"
		cfg := liveDiscoveryConfig(t, a, b)
		cfg.Receiver.Capability.Relays = []string{a, b}
		dial := cfg.Dial
		start := time.Now()
		var probes []time.Duration
		cfg.Dial = func(ctx context.Context, c relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if c.RelayBaseURL == b {
				return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
			}
			probes = append(probes, time.Since(start))
			if len(probes) == 1 {
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			return dial(ctx, c)
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter:      func(d time.Duration) time.Duration { return d },
			WaitTimeout: receiverStopProbeInterval + receiverSlowRetryDelay,
		})
		if err != nil {
			t.Fatal(err)
		}
		set, err := recovery.Replace(t.Context(), cfg)
		set.Close()
		if err != nil || len(probes) != 2 || probes[0] != 0 || probes[1] < receiverStopProbeInterval {
			t.Fatalf("stop probes=%v err=%v", probes, err)
		}
	})
}

func TestStandaloneReceiverDoesNotWaitForPassiveDiscoveryAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := receiverUnavailableConfig("https://one.example")
		changed := make(chan struct{})
		cfg.Discovery = func() ([]string, *PendingDiscovery) {
			return nil, &PendingDiscovery{
				Changed: changed,
				Refresh: func(context.Context, <-chan struct{}) error { return nil },
			}
		}
		set, err := NewReceiver(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close()
		wait, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, _, err = set.WaitReady(wait)
		if _, ok := errors.AsType[*ReceiverJoinFailure](err); !ok {
			t.Fatalf("standalone race did not settle after the last dial: %v", err)
		}
	})
}

func TestReceiverRechecksStopFromDialStartedBeforeAnotherRouteRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b = "http://127.0.0.1:18090", "http://127.0.0.1:18091"
		cfg := liveDiscoveryConfig(t, a, b)
		cfg.Receiver.Capability.Relays = []string{a, b}
		dial := cfg.Dial
		var callsA, callsB int
		cfg.Dial = func(ctx context.Context, c relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if c.RelayBaseURL == a {
				callsA++
				if callsA == 1 {
					return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			callsB++
			if callsB == 1 {
				// A reply initiated in the first round can arrive after
				// the retry. Only a fresh dial can confirm that old stop.
				time.Sleep(time.Second)
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			return dial(ctx, c)
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set, err := recovery.Join(t.Context(), cfg)
		set.Close()
		if err != nil || callsA != 2 || callsB != 2 {
			t.Fatalf("late stop ended the share: err=%v A=%d B=%d", err, callsA, callsB)
		}
	})
}
