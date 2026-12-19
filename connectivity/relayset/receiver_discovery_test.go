package relayset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func TestReceiverTraceExplainsWaveWithoutEligibleRoutes(t *testing.T) {
	clock := &receiverFakeClock{now: time.Unix(1, 0)}
	stream, err := diagnostics.NewStream(8, nil)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{Clock: clock, Diagnostics: stream.Sink()})
	if err != nil {
		t.Fatal(err)
	}
	const cooldown = time.Minute
	config := receiverUnavailableConfig()
	config.Discovery = func() ([]string, *PendingDiscovery) {
		return nil, &PendingDiscovery{Schedule: ScheduleDiscovery(cooldown), Refresh: func(context.Context, <-chan struct{}) error {
			t.Error("discovery ran before the cooldown elapsed")
			return nil
		}}
	}
	if _, err := recovery.Join(t.Context(), config); !errors.Is(err, ErrReceiverUnavailable) {
		t.Fatal(err)
	}
	stream.Close()
	record := <-stream.Records()
	fields := record.Payload()
	if record.Name() != "receive.relay_selection" || fields.Get("discovery").Text() != "backoff" ||
		fields.Get("discovery_retry_ms").Uint() != uint64(cooldown.Milliseconds()) ||
		fields.Get("complete").Bool() || fields.Get("confirmed_stop").Bool() ||
		fields.Get("share_id").Text() != config.Receiver.Capability.ShareID || fields.Get("share_instance_id").Present() {
		t.Fatalf("unexpected discovery trace: %+v", record)
	}
}

func TestReceiverDiscoveryUsesLatestSnapshotAfterFailedRefresh(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			offline := errors.New("previous network offline")
			missing := errors.New("alias still unresolved")
			changed := make(chan struct{})
			refreshed := false
			cfg := receiverUnavailableConfig()
			cfg.Discovery = func() ([]string, *PendingDiscovery) {
				if !refreshed {
					return nil, &PendingDiscovery{Refresh: func(context.Context, <-chan struct{}) error {
						refreshed = true
						return offline
					}}
				}
				select {
				case <-changed:
					if resolved {
						return []string{"https://found.example"}, nil
					}
					return nil, &PendingDiscovery{Schedule: ScheduleDiscovery(time.Minute), Cause: missing}
				default:
					return nil, &PendingDiscovery{Changed: changed, Cause: offline}
				}
			}
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
			if err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(time.Second, func() { close(changed) })
			_, err = recovery.Join(t.Context(), cfg)
			if !errors.Is(err, ErrReceiverUnavailable) || errors.Is(err, offline) || errors.Is(err, missing) == resolved {
				t.Fatalf("resolved=%t, join retained the wrong discovery cause: %v", resolved, err)
			}
		})
	}
}

func TestReceiverDiscoverySharesRetryWindow(t *testing.T) {
	const known = "https://known.example"
	const extra = "https://extra.example"
	const cooldown = 30 * time.Second
	for _, tc := range []struct {
		name         string
		initial      []string
		knownFailure v2.ErrorCode
		window       time.Duration
		wantStop     bool
	}{
		{"alias only", nil, 0, time.Minute, true},
		{"prior stop needs fresh confirmation", []string{known}, v2.ErrorStopped, time.Minute, true},
		{"ordinary retries respect discovery cooldown", []string{known}, v2.ErrorNotFound, time.Minute, true},
		{"join expires before retry", nil, 0, ReceiverInitialWait, false},
	} {
		// Discovery and the relay can wait concurrently. Advancing a fake
		// clock on each Wait would skip over the other worker's deadline.
		run := func(t *testing.T) {
			clock := SystemClock{}
			start := clock.Now()
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
				Clock: clock, WaitTimeout: tc.window,
				Jitter: func(d time.Duration) time.Duration { return d },
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg := receiverUnavailableConfig(tc.initial...)
			var queries, extraDials, knownDials atomic.Int32
			var confirmed, cooldownRead atomic.Bool
			offline := errors.New("offline")
			cfg.Discovery = func() ([]string, *PendingDiscovery) {
				n := queries.Load()
				if n == 2 {
					return []string{extra, extra + "/"}, nil
				}
				p := &PendingDiscovery{Cause: offline}
				// Another link can replace the shared directory's last miss
				// before this link's next dial. Only the first read sees it.
				if n > 0 && !cooldownRead.Swap(true) {
					p.Schedule = ScheduleDiscovery(cooldown)
				}
				p.Refresh = func(context.Context, <-chan struct{}) error {
					if queries.Add(1) == 1 {
						return offline
					}
					if clock.Now().Sub(start) != cooldown {
						t.Errorf("early or late refresh after %s", clock.Now().Sub(start))
					}
					return nil
				}
				return nil, p
			}
			cfg.Dial = func(_ context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
				switch dial.RelayBaseURL {
				case known:
					if knownDials.Add(1) == 2 && tc.knownFailure == v2.ErrorNotFound && clock.Now().Sub(start) != receiverRetryDelay {
						t.Errorf("alias backoff held the relay retry until %v", clock.Now().Sub(start))
					}
					if clock.Now().Before(start.Add(cooldown)) {
						return nil, &relayv2.RelayError{Code: tc.knownFailure}
					}
					confirmed.Store(true)
				case extra:
					extraDials.Add(1)
				default:
					t.Errorf("unexpected dial %s", dial.RelayBaseURL)
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			_, err = recovery.Join(t.Context(), cfg)
			if !tc.wantStop {
				if !errors.Is(err, ErrReceiverUnavailable) || !errors.Is(err, offline) || queries.Load() != 1 || extraDials.Load() != 0 || clock.Now().Sub(start) != tc.window {
					t.Fatalf("window=%s queries=%d err=%v", clock.Now().Sub(start), queries.Load(), err)
				}
				return
			}
			wantExtra := int32(1)
			if tc.knownFailure == v2.ErrorNotFound {
				// The directory wakes at 30s, but the known route's own retry
				// is due at 32.75s. Confirm the earlier stop in that round.
				wantExtra++
				if elapsed := time.Since(start); elapsed != 32750*time.Millisecond {
					t.Fatalf("directory wake changed the known retry to %v", elapsed)
				}
			}
			if !errors.Is(err, ErrReceiverShareStopped) || queries.Load() != 2 || extraDials.Load() != wantExtra || (len(tc.initial) > 0 && !confirmed.Load()) {
				t.Fatalf("queries=%d known=%d confirmed=%t extra=%d err=%v", queries.Load(), knownDials.Load(), confirmed.Load(), extraDials.Load(), err)
			}
			if tc.knownFailure == v2.ErrorStopped && knownDials.Load() != 2 {
				t.Fatalf("known stop was probed %d times", knownDials.Load())
			}
		}
		t.Run(tc.name, func(t *testing.T) { synctest.Test(t, run) })
	}
}

func TestReceiverDiscoveryWakesOnSnapshotAndCancellation(t *testing.T) {
	for _, cancelJoin := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
			if err != nil {
				t.Fatal(err)
			}
			changed := make(chan struct{})
			cfg := receiverUnavailableConfig()
			cfg.Discovery = func() ([]string, *PendingDiscovery) {
				select {
				case <-changed:
					return []string{"https://found.example"}, nil
				default:
					return nil, &PendingDiscovery{Schedule: ScheduleDiscovery(time.Minute), Changed: changed, Refresh: func(context.Context, <-chan struct{}) error {
						t.Error("snapshot hit should not fetch")
						return nil
					}}
				}
			}
			cfg.Dial = func(context.Context, relayv2.ReceiverConfig) (ReceiverConnection, error) {
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			result := make(chan error, 1)
			go func() { _, err := recovery.Join(ctx, cfg); result <- err }()
			synctest.Wait()
			want := ErrReceiverShareStopped
			if cancelJoin {
				cancel()
				want = context.Canceled
			} else {
				close(changed)
			}
			if err := <-result; !errors.Is(err, want) || time.Since(start) != 0 {
				t.Fatalf("cancel=%t elapsed=%s err=%v", cancelJoin, time.Since(start), err)
			}
		})
	}
}

func TestStalledRelayAdmitsSharedSnapshotWithoutAnotherRead(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Minute} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const known, extra = "https://known.example", "https://extra.example"
				cfg := receiverUnavailableConfig(known)
				changed := make(chan struct{})
				var reads atomic.Int32
				cfg.Discovery = func() ([]string, *PendingDiscovery) {
					select {
					case <-changed:
						return []string{extra}, nil
					default:
						if delay > 0 {
							return nil, &PendingDiscovery{Changed: changed, Schedule: ScheduleDiscovery(delay)}
						}
						return nil, &PendingDiscovery{Changed: changed, Refresh: func(context.Context, <-chan struct{}) error {
							reads.Add(1)
							return nil
						}}
					}
				}
				dialed := make(chan string, 3)
				cfg.Dial = func(ctx context.Context, dial relayv2.ReceiverConfig) (ReceiverConnection, error) {
					dialed <- dial.RelayBaseURL
					<-ctx.Done()
					return nil, ctx.Err()
				}
				set, err := NewReceiver(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer set.Close()
				synctest.Wait()
				close(changed)
				synctest.Wait()
				wantReads := int32(0)
				if delay == 0 {
					wantReads = 1
				}
				if len(dialed) != 2 || <-dialed != known || <-dialed != extra || reads.Load() != wantReads {
					t.Fatalf("shared snapshot missed or queried again, reads=%d", reads.Load())
				}
			})
		})
	}
}

func TestDiscoveryAdmitsEachBatchOnceAndStopsWaitingWhenComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "https://one.example"
		const b = "https://two.example"
		first, second := make(chan struct{}), make(chan struct{})
		var reads atomic.Int32
		finished := make(chan struct{})
		refresh := func(ctx context.Context, _ <-chan struct{}) error {
			reads.Add(1)
			defer close(finished)
			<-ctx.Done()
			return ctx.Err()
		}
		cfg := receiverUnavailableConfig()
		cfg.Discovery = func() ([]string, *PendingDiscovery) {
			select {
			case <-second:
				return []string{a, b}, nil
			default:
			}
			select {
			case <-first:
				return []string{a}, &PendingDiscovery{Refresh: refresh, Changed: second}
			default:
				return nil, &PendingDiscovery{Refresh: refresh, Changed: first}
			}
		}
		dialed := make(chan string, 3)
		cfg.Dial = func(_ context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
			dialed <- cfg.RelayBaseURL
			return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
		}
		receiver, err := NewReceiver(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		synctest.Wait()
		close(first)
		synctest.Wait()
		if len(dialed) != 1 || <-dialed != a || receiver.AllRelaysStopped() {
			t.Fatal("first route should be attempted without concluding that the entire share stopped")
		}
		close(second)
		synctest.Wait()
		if len(dialed) != 1 || <-dialed != b || !receiver.AllRelaysStopped() || reads.Load() != 1 {
			t.Fatalf("expected both routes in one discovery pass, refreshes=%d", reads.Load())
		}
		select {
		case <-finished:
		default:
			t.Fatal("complete link is still waiting on other links")
		}
	})
}

func liveDiscoveryConfig(t *testing.T, known, extra string) ReceiverConfig {
	t.Helper()
	sender, factory := newInMemoryLiveSender(t, known, extra)
	config := ReceiverConfig{Receiver: liveshare.ReceiverConfig{Capacity: testReceiveCapacity(t), Capability: sender.Capability()}}
	config.Receiver.Capability.Relays = []string{known}
	var workers sync.WaitGroup
	t.Cleanup(workers.Wait)
	config.Dial = func(_ context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
		endpoint, err := v2.NormalizeRelayEndpoint(cfg.RelayBaseURL)
		if err != nil {
			return nil, err
		}
		left, right := newMemoryPipe()
		workers.Go(func() {
			admission, err := factory.AdmitChannel(context.Background(), left)
			if err != nil {
				_ = left.Close()
				return
			}
			if admission.Session != nil {
				<-admission.Session.Done()
				admission.Session.Close()
			}
		})
		return &stagedCloseReceiverConnection{descriptor: sender.Registration().Descriptor, channel: right, endpoint: endpoint, done: make(chan struct{})}, nil
	}
	return config
}

func TestDiscoveryBackoffEndsWithJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a = "http://127.0.0.1:18090"
		const b = "http://127.0.0.1:18091"
		config := liveDiscoveryConfig(t, a, b)
		start := time.Now()
		changed := make(chan struct{})
		var lookups atomic.Int32
		config.Discovery = func() ([]string, *PendingDiscovery) {
			lookups.Add(1)
			return nil, &PendingDiscovery{
				Schedule: ScheduleDiscovery(time.Second), Changed: changed,
				Refresh: func(context.Context, <-chan struct{}) error {
					t.Error("successful join started another mirror search")
					return nil
				},
			}
		}
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		set, err := recovery.Join(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close()
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("known relay waited for discovery: %s", elapsed)
		}
		close(changed)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if lookups.Load() != 1 {
			t.Fatalf("directory polling continued after join: %d lookups", lookups.Load())
		}
	})
}

func TestReceiverDiscoveryCanResumeAfterKnownPathWon(t *testing.T) {
	const a = "http://127.0.0.1:18090"
	const b = "http://127.0.0.1:18091"
	config := liveDiscoveryConfig(t, a, b)
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{WaitTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var queries, aDials, bDials atomic.Int32
	started, retried := make(chan struct{}), make(chan struct{})
	config.Discovery = func() ([]string, *PendingDiscovery) {
		if queries.Load() == 2 {
			return []string{a + "/", b}, nil
		}
		return nil, &PendingDiscovery{Refresh: func(ctx context.Context, _ <-chan struct{}) error {
			if queries.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			select {
			case <-retried:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
	}
	dial := config.Dial
	config.Dial = func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
		if cfg.RelayBaseURL == a {
			if attempt := aDials.Add(1); attempt > 1 {
				if attempt == 2 {
					close(retried)
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			}
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			bDials.Add(1)
		}
		return dial(ctx, cfg)
	}
	first, err := recovery.Join(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	second, err := recovery.Replace(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	if queries.Load() != 2 || aDials.Load() != 2 || bDials.Load() != 1 {
		t.Fatalf("queries=%d a=%d b=%d", queries.Load(), aDials.Load(), bDials.Load())
	}
}
