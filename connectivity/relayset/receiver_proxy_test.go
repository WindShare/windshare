package relayset

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverProxyStandbyOnFailover(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Authentication, proxyroute.Certificate} {
		t.Run(string(problem), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const primary, backup = "http://127.0.0.1:18090", "https://relay.example"
				cfg := liveDiscoveryConfig(t, primary, backup)
				cfg.Receiver.Capability.Relays = []string{backup, primary}
				dial := cfg.Dial
				var primaryDials, backupDials atomic.Int32
				blocked := make(chan struct{})
				cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
					if req.RelayBaseURL == backup {
						if backupDials.Add(1) == 1 {
							close(blocked)
							return nil, &relayv2.WebSocketDialError{Cause: &proxyroute.Failure{Problem: problem}}
						}
						return dial(ctx, req)
					}
					<-blocked
					if primaryDials.Add(1) > 2 {
						return nil, &relayv2.RelayError{Code: v2.ErrorAdmission, RetryAfter: time.Minute}
					}
					return dial(ctx, req)
				}
				owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{
					WaitTimeout: time.Second,
					Observe: func(event ReceiverRecoveryObservation) {
						if event.Endpoint == backup && event.Phase == ReceiverRecoveryConnecting && event.Reconnecting != (event.Attempt > 1) {
							t.Errorf("incorrect reconnect scope for standby dial: %+v", event)
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				for _, open := range []func(context.Context, ReceiverConfig) (*Receiver, error){owner.Join, owner.Replace} {
					start := time.Now()
					set, err := open(t.Context(), cfg)
					if err != nil {
						t.Fatal(err)
					}
					runtime, conn, err := set.WaitReady(t.Context())
					if err != nil || time.Since(start) != 0 {
						set.Close()
						t.Fatalf("healthy primary delayed: elapsed=%v err=%v", time.Since(start), err)
					}
					time.Sleep(2 * receiverSlowRetryDelay)
					_ = conn.Close()
					synctest.Wait()
					set.Close()
					if !runtime.PathsExhausted() || backupDials.Load() != 1 {
						t.Fatalf("exhausted=%v standby dials=%d", runtime.PathsExhausted(), backupDials.Load())
					}
				}
				start := time.Now()
				next, err := owner.Replace(t.Context(), cfg)
				if err != nil {
					t.Fatalf("standby unavailable: %v, dials=%d", err, backupDials.Load())
				}
				defer next.Close()
				if primaryDials.Load() != 3 || backupDials.Load() != 2 || time.Since(start) != 0 {
					t.Fatalf("primary=%d standby=%d elapsed=%v", primaryDials.Load(), backupDials.Load(), time.Since(start))
				}
			})
		})
	}
}

func TestReceiverProxyStandbyDiagnosis(t *testing.T) {
	for _, problem := range []proxyroute.Problem{proxyroute.Authentication, proxyroute.Certificate} {
		t.Run(string(problem), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const primary, backup = "https://a.example", "https://b.example"
				owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{Jitter: func(d time.Duration) time.Duration { return d }})
				if err != nil {
					t.Fatal(err)
				}
				owner.observe(primary, 1, ReceiverRecoveryConnected, 0, nil, nil)
				auth := &proxyroute.Failure{Problem: proxyroute.Authentication}
				owner.recordFailure(backup, auth)
				cfg := receiverUnavailableConfig(primary, backup)
				reply := make(chan struct{})
				var attempts atomic.Int32
				cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
					if req.RelayBaseURL == backup {
						attempts.Add(1)
						select {
						case <-reply:
							return nil, &proxyroute.Failure{Problem: problem}
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return nil, auth
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					set, err := owner.Replace(ctx, cfg)
					set.Close()
					done <- err
				}()
				synctest.Wait()
				if cause := owner.ReconnectCause(); cause != nil {
					t.Errorf("old standby refusal used during active dial: %v", cause)
				}
				close(reply)
				synctest.Wait()
				cause := owner.ReconnectCause()
				time.Sleep(3 * receiverSlowRetryDelay)
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if attempts.Load() != 1 {
					t.Fatalf("standby dials=%d", attempts.Load())
				}
				if problem == proxyroute.Authentication {
					if f := proxyroute.OnlyFailure(cause); f == nil || f.Problem != problem {
						t.Fatalf("missing authentication diagnosis: %v", cause)
					}
				} else if cause != nil {
					t.Fatalf("standby dials=%d, reconnect cause=%v", attempts.Load(), cause)
				}
			})
		})
	}
}

func TestReceiverProxyStandbyWaitsForEveryPreferredRoute(t *testing.T) {
	const slow, busy, backup = "https://slow.example", "https://busy.example", "https://backup.example"
	for _, success := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			cfg := liveDiscoveryConfig(t, slow, backup)
			cfg.Receiver.Capability.Relays = []string{busy, slow, backup}
			owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{WaitTimeout: ReceiverInitialWait})
			if err != nil {
				t.Fatal(err)
			}
			owner.recordFailure(backup, &proxyroute.Failure{Problem: proxyroute.Certificate})
			dial := cfg.Dial
			start := time.Now()
			const initialDelay = 2 * time.Second
			var backupDials atomic.Int32
			cfg.Dial = func(ctx context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
				switch req.RelayBaseURL {
				case busy:
					return nil, relayv2.ErrClosed
				case slow:
					time.Sleep(initialDelay)
					if !success {
						return nil, &relayv2.RelayError{Code: v2.ErrorAccessDenied}
					}
				case backup:
					backupDials.Add(1)
				}
				return dial(ctx, req)
			}
			next, err := owner.Replace(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			synctest.Wait()
			want := int32(1)
			if success {
				want = 0
			}
			if time.Since(start) != initialDelay || backupDials.Load() != want {
				t.Fatalf("preferred success=%v elapsed=%v standby dials=%d", success, time.Since(start), backupDials.Load())
			}
		})
	}
}

func TestReceiverProxyStandbyIsOnlyRemainingCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backup = "https://backup.example"
		owner, err := NewReceiverRecovery(ReceiverRecoveryOptions{WaitTimeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		owner.recordFailure("config", &proxyroute.Failure{Problem: proxyroute.Configuration})
		owner.recordFailure("protocol", relayv2.ErrProtocol)
		owner.recordFailure("identity", ErrReceiverAuthentication)
		owner.recordFailure(backup, &proxyroute.Failure{Problem: proxyroute.Certificate})
		cfg := receiverUnavailableConfig("config", "protocol", "identity", backup)
		var calls atomic.Int32
		blocked := &proxyroute.Failure{Problem: proxyroute.Authentication}
		cfg.Dial = func(_ context.Context, req relayv2.ReceiverConfig) (ReceiverConnection, error) {
			if req.RelayBaseURL != backup {
				t.Errorf("redialed rejected route %s", req.RelayBaseURL)
			}
			calls.Add(1)
			return nil, blocked
		}
		start := time.Now()
		_, err = owner.Replace(t.Context(), cfg)
		failure, ok := errors.AsType[*ReceiverJoinFailure](err)
		if !ok || !errors.Is(err, blocked) || failure.RetryCause() != nil || calls.Load() != 1 || time.Since(start) != 0 {
			t.Fatalf("err=%v dials=%d elapsed=%v", err, calls.Load(), time.Since(start))
		}
	})
}
