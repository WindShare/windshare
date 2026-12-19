package cli

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/testoutputroot"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

// Run the same engine request as an interactive get. The first connection must
// reach a transfer job so each retry reopens a real retained output operation.
func TestGetManualRetryRetainsOnlyLiveRelayCooldowns(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refusal    *relayv2.RelayError
		pauses     []time.Duration
		restoredAt time.Duration
	}{
		{
			name:       "cooldown survives a rejoin that times out without dialing",
			refusal:    &relayv2.RelayError{Code: v2.ErrorAccessUnavailable, RetryAfter: 30 * time.Second},
			pauses:     []time.Duration{2 * time.Second, 4 * time.Second},
			restoredAt: 30 * time.Second,
		},
		{
			name:    "access policy can change while paused",
			refusal: &relayv2.RelayError{Code: v2.ErrorAccessDenied},
			pauses:  []time.Duration{0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender, factory := newInMemoryGetSender(t)
			clock := &getRecoveryClock{}
			start := clock.Now()
			var accepted sync.WaitGroup
			t.Cleanup(accepted.Wait)
			var dials atomic.Int32
			dial := func(ctx context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
				attempt := dials.Add(1)
				if attempt == 2 {
					return nil, tc.refusal
				}
				if attempt > 2 && clock.Now().Sub(start) != tc.restoredAt {
					t.Errorf("dial %d at %s, want %s", attempt, clock.Now().Sub(start), tc.restoredAt)
				}
				sw, rw := newTestFramePipe()
				accepted.Go(func() {
					var wire framechannel.Channel = sw
					if attempt == 1 {
						wire = &dropAfterSendChannel{Channel: sw, closePeer: rw.Close, dropAfterFrames: 4}
					}
					runtime, err := factory.Accept(ctx, wire)
					if err == nil && runtime != nil {
						<-runtime.Done()
						runtime.Close()
					}
				})
				return &inMemoryReceiveConnection{descriptor: sender.Registration().Descriptor, channel: rw}, nil
			}
			application, err := engine.New(engine.Config{Receive: engine.ReceiveDependencies{
				ReceiverDial: dial, Recovery: engine.ReceiveRecoverySettings{
					Clock: clock, Jitter: func(d time.Duration) time.Duration { return d },
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := application.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			root := testoutputroot.New(t).RootPath
			var pauses []time.Duration
			task, err := application.StartReceive(t.Context(), engine.ReceiveRequest{
				Capability: sender.Capability(), Connectivity: engine.ConnectivityRelayOnly,
				Output: filesystem.FilesystemOutput{RootPath: root, CreateRoot: true}, Destination: root, WaitTimeout: 2 * time.Second,
				OnPause: func(ctx context.Context, p engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
					pauses = append(pauses, clock.Now().Sub(start))
					if len(pauses) > len(tc.pauses) || !p.Allows(engine.ReceiveRecoveryRetry) || p.Operation.IsZero() {
						t.Errorf("unexpected pause %d: %+v", len(pauses), p.Recovery)
						return engine.ReceiveRecoveryExit, nil
					}
					if want := tc.restoredAt - clock.Now().Sub(start); p.RelayRetryAfter != want {
						t.Errorf("remaining relay wait=%v, want %v", p.RelayRetryAfter, want)
					}
					if len(pauses) == 2 {
						// Leave less than one ordinary retry interval on the clock.
						// Waiting at the prompt must neither reset nor extend the cooldown.
						const remaining = 100 * time.Millisecond
						if err := clock.Wait(ctx, p.RelayRetryAfter-remaining, nil); err != nil {
							return engine.ReceiveRecoveryExit, err
						}
					}
					return engine.ReceiveRecoveryRetry, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := task.Wait(t.Context())
			if err != nil || result.Outcome != engine.OutcomeSuccess || dials.Load() != 3 || !slices.Equal(pauses, tc.pauses) {
				t.Fatalf("pauses=%v dials=%d outcome=%v err=%v wait=%v", pauses, dials.Load(), result.Outcome, result.Err, err)
			}
		})
	}
}
