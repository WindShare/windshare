package peerset

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestPreparePhaseHintSettlement(t *testing.T) {
	t.Run("prepare-phase remote network change satisfied by final wave attempt does not skip nextWave on failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			prepareEntered := make(chan struct{})
			releasePrepare := make(chan struct{})
			attempts := make(chan *fakeAttempt, 6)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					attemptNum++
					if attemptNum == AttemptsPerWave {
						close(prepareEntered)
						<-releasePrepare
					}
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							a := newAttempt()
							attempts <- a
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			receive(t, prepareEntered)
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
			close(releasePrepare)

			finalAttempt := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()
			if hints := pendingHints(path); hints.remoteNetwork {
				t.Fatalf("started attempt retained prepare-phase remoteNetwork hint: %+v", hints)
			}

			_ = finalAttempt.Close()
			backoff := nextTimer(t, clock, time.Duration(AttemptsPerWave)*time.Second)
			clock.advance(time.Duration(AttemptsPerWave) * time.Second)
			backoff.fire(clock.Now())
			synctest.Wait()

			nextTimer(t, clock, RefillWindow-6*time.Second)
			select {
			case <-attempts:
				t.Fatal("stale prepare-phase remoteNetwork hint bypassed nextWave after fresh attempt failed")
			default:
			}
		})
	})

	t.Run("prepare-phase mapping notices settle on start and preserve deferred opportunity and mapping delay", func(t *testing.T) {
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

			prepareEntered := make(chan int, AttemptsPerWave)
			releasePrepare := make(chan struct{})
			attempts := make(chan *fakeAttempt, 6)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Native:  native,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					attemptNum++
					if attemptNum <= 2 {
						prepareEntered <- attemptNum
						<-releasePrepare
					}
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							a := newAttempt()
							attempts <- a
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			// Attempt 1 receives RemoteMappingReady during Prepare; starting Attempt 1
			// settles it so failing Attempt 1 keeps 1s backoff and does not burn p.deferred.
			if got := receive(t, prepareEntered); got != 1 {
				t.Fatalf("first prepare attempt = %d, want 1", got)
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
			releasePrepare <- struct{}{}

			first := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()
			if hints := pendingHints(path); hints.remoteMapping {
				t.Fatalf("started attempt 1 retained prepare-phase remoteMapping hint: %+v", hints)
			}
			_ = first.Close()
			backoff1 := nextPathTimer(t, clock, time.Second)
			clock.advance(time.Second)
			backoff1.fire(clock.Now())

			// Attempt 2 starts without consuming p.deferred and receives LocalMappingReady
			// during Prepare; starting Attempt 2 settles it so Attempt 3 still waits MappingOpportunityDelay.
			if got := receive(t, prepareEntered); got != 2 {
				t.Fatalf("second prepare attempt = %d, want 2", got)
			}
			if path.deferred == nil {
				t.Fatal("settled prepare-phase remoteMapping caused attempt 2 to consume deferred reservation")
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{LocalMappingReady: true})
			releasePrepare <- struct{}{}

			second := receive(t, attempts)
			nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
			synctest.Wait()
			if hints := pendingHints(path); hints.localMapping {
				t.Fatalf("started attempt 2 retained prepare-phase localMapping hint: %+v", hints)
			}
			_ = second.Close()
			backoff2 := nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)
			clock.advance(2 * time.Second)
			backoff2.fire(clock.Now())

			// Wave elapsed time is 3s; MappingOpportunityDelay wait is 7s.
			mappingWait := nextPathTimer(t, clock, MappingOpportunityDelay-3*time.Second, nativepeer.ControlRefresh-time.Second, nativepeer.ControlRefresh-3*time.Second)
			select {
			case <-attempts:
				t.Fatal("settled prepare-phase localMapping bypassed MappingOpportunityDelay before attempt 3")
			default:
			}
			clock.advance(MappingOpportunityDelay - 3*time.Second)
			mappingWait.fire(clock.Now())
			receive(t, attempts)
		})
	})

	t.Run("start-window remote and mapping hints remain pending when newer than pre-start snapshot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			prepareEntered := make(chan struct{})
			releasePrepare := make(chan struct{})
			startEntered := make(chan struct{})
			releaseStart := make(chan struct{})
			attempts := make(chan *fakeAttempt, 6)
			attemptNum := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					attemptNum++
					current := attemptNum
					if current == AttemptsPerWave {
						close(prepareEntered)
						<-releasePrepare
					}
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							if current == AttemptsPerWave {
								close(startEntered)
								<-releaseStart
							}
							a := newAttempt()
							attempts <- a
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			for i := 1; i < AttemptsPerWave; i++ {
				attempt := receive(t, attempts)
				nextTimer(t, clock, DefaultAttemptBudget)
				_ = attempt.Close()
				backoff := time.Duration(i) * time.Second
				timer := nextTimer(t, clock, backoff)
				clock.advance(backoff)
				timer.fire(clock.Now())
			}

			// First RemoteNetworkChanged arrives during Prepare (will be covered by snapshot).
			receive(t, prepareEntered)
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
			close(releasePrepare)

			// A newer RemoteNetworkChanged plus mapping hints arrive while start() is running.
			receive(t, startEntered)
			path.handleNativeChange(t.Context(), nativepeer.Change{
				RemoteNetworkChanged: true,
				RemoteMappingReady:   true,
				LocalMappingReady:    true,
			})
			close(releaseStart)

			finalAttempt := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			synctest.Wait()
			if hints := pendingHints(path); !hints.remoteNetwork || !hints.remoteMapping || !hints.localMapping {
				t.Fatalf("start-window hints were cleared: %+v", hints)
			}

			// Failing the final attempt must skip backoff and RefillWindow to start Wave 2 immediately.
			_ = finalAttempt.Close()
			receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			if path.hasConnectivityHint() {
				t.Fatalf("fresh wave leaked hints after immediate wake: %+v", pendingHints(path))
			}
		})
	})

	t.Run("failed start settles pre-start hints in afterAttempt while preserving deferred capacity hints", func(t *testing.T) {
		clock := newClock()
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:           owner,
			ctx:             t.Context(),
			demand:          ContentDemand,
			config:          PathConfig{Demand: ContentDemand, Content: newTestLaneOwner()},
			wake:            make(chan struct{}, 1),
			resourceChanges: make(chan struct{}, 1),
		}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			RemoteNetworkChanged: true,
			RemoteMappingReady:   true,
			LocalMappingReady:    true,
		})
		exec := path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				return nil, errors.New("start failed")
			},
			v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		// executeStart leaves failed-start settlement to afterAttempt so deferred
		// capacity errors preserve hints while ordinary failures obey backoff.
		if hints := pendingHints(path); !hints.remoteNetwork || !hints.remoteMapping || !hints.localMapping {
			t.Fatalf("executeStart cleared failed-start hints before afterAttempt: %+v", hints)
		}
		path.settleFailedAttemptHints(exec.preHints, exec.generation)
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("afterAttempt failed-start settlement retained stale hints: %+v", hints)
		}
	})

	t.Run("start timeout settles pre-start hints on current generation while preserving start-window hints", func(t *testing.T) {
		for _, returnAttempt := range []bool{false, true} {
			name := "nil attempt"
			if returnAttempt {
				name = "returned attempt raced with watchdog"
			}
			t.Run(name, func(t *testing.T) {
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
					config:            PathConfig{Demand: ContentDemand, Content: newTestLaneOwner()},
					wake:              make(chan struct{}, 1),
					resourceChanges:   make(chan struct{}, 1),
				}
				path.handleNativeChange(t.Context(), nativepeer.Change{
					LocalNetworkChanged:  true,
					NetworkGenerationID:  2,
					RemoteNetworkChanged: true,
					RemoteMappingReady:   true,
					LocalMappingReady:    true,
				})

				var returned *fakeAttempt
				exec := path.executeStart(
					func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						cap := nextTimer(t, clock, DefaultAttemptBudget)
						clock.advance(DefaultAttemptBudget)
						cap.fire(clock.Now())
						<-ctx.Done()
						if returnAttempt {
							returned = newAttempt()
							return returned, nil
						}
						return nil, ctx.Err()
					},
					v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
					DefaultAttemptBudget,
					func(time.Duration) {},
				)
				if exec.progress != attemptStarted || !errors.Is(exec.result.Cause, context.DeadlineExceeded) || exec.result.Stopped {
					t.Fatalf("timed-out start = (%+v, %v), want (DeadlineExceeded, attemptStarted)", exec.result, exec.progress)
				}
				if returned != nil && !signalled(returned.Done()) {
					t.Fatal("timed-out start did not close returned attempt")
				}
				if hints := pendingHints(path); hints.any() {
					t.Fatalf("timed-out current-generation start retained pre-start hints: %+v", hints)
				}

				// Newer remote/mapping hints arriving while start() blocks until
				// timeout must remain pending even as pre-start hints settle.
				path.handleNativeChange(t.Context(), nativepeer.Change{
					RemoteMappingReady: true,
					LocalMappingReady:  true,
				})
				_ = path.executeStart(
					func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
						path.handleNativeChange(t.Context(), nativepeer.Change{RemoteNetworkChanged: true})
						cap := nextTimer(t, clock, DefaultAttemptBudget)
						clock.advance(DefaultAttemptBudget)
						cap.fire(clock.Now())
						<-ctx.Done()
						return nil, ctx.Err()
					},
					v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
					DefaultAttemptBudget,
					func(time.Duration) {},
				)
				if hints := pendingHints(path); !hints.remoteNetwork || hints.remoteMapping || hints.localMapping {
					t.Fatalf("start-window hint state after timeout = %+v, want remoteNetwork only", hints)
				}
			})
		}
	})

	t.Run("start timeout preserves hints when local generation is stale or replaced mid-start", func(t *testing.T) {
		t.Run("mid-start local network switch", func(t *testing.T) {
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
				config:            PathConfig{Demand: ContentDemand, Content: newTestLaneOwner()},
				wake:              make(chan struct{}, 1),
				resourceChanges:   make(chan struct{}, 1),
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})

			exec := path.executeStart(
				func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
					path.handleNativeChange(t.Context(), nativepeer.Change{
						LocalNetworkChanged: true,
						NetworkGenerationID: 2,
					})
					cap := nextTimer(t, clock, DefaultAttemptBudget)
					clock.advance(DefaultAttemptBudget)
					cap.fire(clock.Now())
					<-ctx.Done()
					return nil, ctx.Err()
				},
				v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
				DefaultAttemptBudget,
				func(time.Duration) {},
			)
			if exec.progress != attemptStarted || !errors.Is(exec.result.Cause, context.DeadlineExceeded) || exec.result.Stopped {
				t.Fatalf("timed-out start = (%+v, %v), want (DeadlineExceeded, attemptStarted)", exec.result, exec.progress)
			}
			if hints := pendingHints(path); !hints.localNetwork || !hints.remoteMapping {
				t.Fatalf("mid-start local switch hints were cleared on timeout: %+v", hints)
			}
		})

		t.Run("stale native lease generation", func(t *testing.T) {
			clock := newClock()
			source := &mutableNetworkSource{
				state: networkstate.State{
					Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
				},
			}
			native := newTestNative(t, nativepeer.Config{
				Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
				Now:          clock.Now,
				Reachability: reachability.New(reachability.Config{Now: clock.Now}),
				Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
					return nil, errors.New("capture")
				},
			})
			defer native.Close(t.Context())

			sessionID := protocolsession.ProtocolSessionID{97}
			pathID := v2signal.PeerPathID{97}
			if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
				t.Fatal(err)
			}
			_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
				ProtocolSessionID: [16]byte(sessionID),
				Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
			})
			source.mu.Lock()
			source.state.ResumeSequence++
			source.mu.Unlock()
			native.Maintain(t.Context())
			clock.advance(time.Millisecond)
			native.Maintain(t.Context())

			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			path := &Path{
				owner:             owner,
				key:               pathKey{session: sessionID, path: pathID},
				ctx:               t.Context(),
				demand:            ContentDemand,
				resourceActive:    true,
				networkGeneration: 1,
				config:            PathConfig{Demand: ContentDemand, Native: native, Content: newTestLaneOwner()},
				wake:              make(chan struct{}, 1),
				resourceChanges:   make(chan struct{}, 1),
			}
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged:  true,
				NetworkGenerationID:  2,
				RemoteNetworkChanged: true,
				RemoteMappingReady:   true,
			})

			exec := path.executeStart(
				func(ctx context.Context, _ v2signal.Binding) (Attempt, error) {
					cap := nextTimer(t, clock, DefaultAttemptBudget)
					clock.advance(DefaultAttemptBudget)
					cap.fire(clock.Now())
					<-ctx.Done()
					return nil, ctx.Err()
				},
				v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
				DefaultAttemptBudget,
				func(time.Duration) {},
			)
			if exec.progress != attemptStarted || !errors.Is(exec.result.Cause, context.DeadlineExceeded) || exec.result.Stopped {
				t.Fatalf("stale timed-out start = (%+v, %v), want (DeadlineExceeded, attemptStarted)", exec.result, exec.progress)
			}
			if hints := pendingHints(path); !hints.localNetwork || !hints.remoteNetwork || !hints.remoteMapping {
				t.Fatalf("stale-generation start timeout cleared hints: %+v", hints)
			}
		})
	})

	t.Run("stale-generation start preserves prepare-phase remote and mapping hints until replacement generation starts", func(t *testing.T) {
		clock := newClock()
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		defer native.Close(t.Context())

		sessionID := protocolsession.ProtocolSessionID{95}
		pathID := v2signal.PeerPathID{95}
		if _, err := native.SetDemand([16]byte(sessionID), pathID, true, false); err != nil {
			t.Fatal(err)
		}
		_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
			ProtocolSessionID: [16]byte(sessionID),
			Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
		})
		source.mu.Lock()
		source.state.ResumeSequence++
		source.mu.Unlock()
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)
		native.Maintain(t.Context())

		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		path := &Path{
			owner:             owner,
			key:               pathKey{session: sessionID, path: pathID},
			ctx:               t.Context(),
			demand:            ContentDemand,
			resourceActive:    true,
			networkGeneration: 1,
			config:            PathConfig{Demand: ContentDemand, Native: native, Content: newTestLaneOwner()},
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
		}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged:  true,
			NetworkGenerationID:  2,
			RemoteNetworkChanged: true,
			RemoteMappingReady:   true,
		})
		select {
		case <-path.wake:
		default:
		}

		stale := path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				return newAttempt(), nil
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{2}, AttemptSequence: 2},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if stale.progress != attemptStarted || !errors.Is(stale.result.Cause, errNetworkGenerationReplaced) {
			t.Fatalf("stale-generation start = (%+v, %v), want (errNetworkGenerationReplaced, attemptStarted)", stale.result, stale.progress)
		}
		if hints := pendingHints(path); !hints.localNetwork || !hints.remoteNetwork || !hints.remoteMapping {
			t.Fatalf("stale-generation start swallowed hints: %+v", hints)
		}

		// Once replacement starts on gen 2, all pre-start hints settle together.
		_ = path.executeStart(
			func(context.Context, v2signal.Binding) (Attempt, error) {
				_, _ = native.NewPeerConnection(t.Context(), nativepeer.AttemptRequest{
					ProtocolSessionID: [16]byte(sessionID),
					Binding:           v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{3}, AttemptSequence: 3},
				})
				a := newAttempt()
				_ = a.Close()
				return a, nil
			},
			v2signal.Binding{PeerPathID: pathID, AttemptID: v2signal.AttemptID{3}, AttemptSequence: 3},
			DefaultAttemptBudget,
			func(time.Duration) {},
		)
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("gen-2 replacement retained settled pre-start hints: %+v", hints)
		}
	})

	t.Run("switch during backoff consumes localNetwork on rotation so gen-2 Prepare failure obeys backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := newClock()
			owner, err := newTestPeerSet(t, Config{Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			attempts := make(chan *fakeAttempt, 6)
			prepareCalls := 0
			path, err := owner.Open(t.Context(), PathConfig{
				Demand:  ContentDemand,
				Content: newTestLaneOwner(),
				Prepare: func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error) {
					prepareCalls++
					if prepareCalls == AttemptsPerWave {
						return PreparedStarter{}, nativepeer.ErrAdmission
					}
					return PreparedStarter{
						Close: func() {},
						Start: func(context.Context, v2signal.Binding) (Attempt, error) {
							a := newAttempt()
							attempts <- a
							return a, nil
						},
					}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer path.Close()

			first := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			path.mu.Lock()
			path.networkGeneration = 1
			path.mu.Unlock()
			_ = first.Close()
			backoff1 := nextTimer(t, clock, time.Second)
			clock.advance(time.Second)
			backoff1.fire(clock.Now())

			second := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			_ = second.Close()
			nextTimer(t, clock, 2*time.Second)
			synctest.Wait()

			// Rotating to gen 2 launches Attempt 1 immediately, and once Attempt 1
			// fails Prepare, its pre-Prepare hints settle so Attempt 2 obeys the 1s
			// backoff instead of 0ms-spinning through the wave.
			path.handleNativeChange(t.Context(), nativepeer.Change{
				LocalNetworkChanged:  true,
				NetworkGenerationID:  2,
				RemoteNetworkChanged: true,
			})
			synctest.Wait()

			select {
			case <-attempts:
				t.Fatal("failed gen-2 Prepare bypassed 1s retry backoff")
			default:
			}
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("failed gen-2 Prepare retained stale hints: %+v", hints)
			}
			wave2Backoff := nextTimer(t, clock, time.Second)
			clock.advance(time.Second)
			wave2Backoff.fire(clock.Now())

			wave2 := receive(t, attempts)
			nextTimer(t, clock, DefaultAttemptBudget)
			if hints := pendingHints(path); hints.any() {
				t.Fatalf("wave 2 attempt retained stale hints: %+v", hints)
			}
			_ = wave2.Close()
			nextTimer(t, clock, 2*time.Second)
		})
	})

	t.Run("a stale lease cannot spend the first attempt of the replacement wave", func(t *testing.T) {
		clock := newClock()
		source := &mutableNetworkSource{
			state: networkstate.State{
				Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}},
			},
		}
		native := newTestNative(t, nativepeer.Config{
			Monitor:      networkstate.NewMonitor(source, time.Nanosecond),
			Now:          clock.Now,
			Reachability: reachability.New(reachability.Config{Now: clock.Now}),
			Connect: func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
				return nil, errors.New("capture")
			},
		})
		defer native.Close(t.Context())

		sessionID := protocolsession.ProtocolSessionID{96}
		pathID := v2signal.PeerPathID{96}
		owner, err := newTestPeerSet(t, Config{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		attempts := make(chan *fakeAttempt, 6)
		staleStarted := make(chan struct{}, 1)
		startCalls := 0
		path, err := owner.Open(t.Context(), PathConfig{
			SessionID:  sessionID,
			PeerPathID: pathID,
			Demand:     ContentDemand,
			Native:     native,
			Content:    newTestLaneOwner(),
			Start: func(ctx context.Context, binding v2signal.Binding) (Attempt, error) {
				startCalls++
				switch startCalls {
				case 1, AttemptsPerWave + 1:
					_, _ = native.NewPeerConnection(ctx, nativepeer.AttemptRequest{
						ProtocolSessionID: [16]byte(sessionID),
						Binding:           binding,
					})
				case AttemptsPerWave:
					// Leave native on the gen-1 lease so executeStart detects a stale generation.
					staleStarted <- struct{}{}
				}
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
		nextPathTimer(t, clock, DefaultAttemptBudget)
		if got := native.Generation([16]byte(sessionID), pathID); got != 1 {
			t.Fatalf("native.Generation after attempt 1 = %d, want 1", got)
		}
		_ = first.Close()
		backoff1 := nextPathTimer(t, clock, time.Second)
		clock.advance(time.Second)
		backoff1.fire(clock.Now())

		second := receive(t, attempts)
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second)
		_ = second.Close()
		nextPathTimer(t, clock, 2*time.Second, nativepeer.ControlRefresh-time.Second)

		// A stale gen-1 lease can still be installed after the change notice.
		// Its interruption must leave the first gen-2 attempt available immediately.
		source.mu.Lock()
		source.state.ResumeSequence++
		source.mu.Unlock()
		native.Maintain(t.Context())
		clock.advance(time.Millisecond)
		native.Maintain(t.Context())

		receive(t, staleStarted)
		_ = receive(t, attempts) // stale Attempt 3
		wave2 := receive(t, attempts)

		refreshAfterSwitch := nativepeer.ControlRefresh - time.Second - time.Millisecond
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second, refreshAfterSwitch)
		nextPathTimer(t, clock, DefaultAttemptBudget, nativepeer.ControlRefresh-time.Second, refreshAfterSwitch)
		if got := native.Generation([16]byte(sessionID), pathID); got != 2 {
			t.Fatalf("native.Generation after wave 2 start = %d, want 2", got)
		}
		_ = wave2.Close()
		nextPathTimer(t, clock, time.Second, nativepeer.ControlRefresh-time.Second, refreshAfterSwitch)
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("gen-2 wave 2 attempt retained stale hints: %+v", hints)
		}
	})

	t.Run("rotated wave clears prior-wave hints uniformly with freshWave and protects deferred on Attempt 1", func(t *testing.T) {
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
		path := &Path{
			owner:             owner,
			ctx:               t.Context(),
			demand:            ContentDemand,
			config:            PathConfig{Demand: ContentDemand, Native: native},
			networkGeneration: 1,
			wake:              make(chan struct{}, 1),
			resourceChanges:   make(chan struct{}, 1),
		}
		wave := recoveryWave{started: clock.Now(), attempts: 1, opportunities: 1}
		path.handleNativeChange(t.Context(), nativepeer.Change{
			LocalNetworkChanged:  true,
			NetworkGenerationID:  2,
			RemoteMappingReady:   true,
			RemoteNetworkChanged: true,
		})
		path.rotateLocalWave(&wave)
		if wave.replacedWatermark != 2 || wave.attempts != 0 || wave.opportunities != 0 || wave.startedAttempts != 0 {
			t.Fatalf("rotateLocalWave wave = %+v, want watermark=2 attempts=0 opportunities=0 startedAttempts=0", wave)
		}
		if hints := pendingHints(path); hints.any() {
			t.Fatalf("rotateLocalWave hint state = %+v, want all prior-wave hints cleared", hints)
		}

		// Even if a fresh RemoteMappingReady arrives right after rotation before
		// Attempt 1 launches, ordinary budget funds Attempt 1 and leaves p.deferred
		// intact for the new router's mapping window.
		path.handleNativeChange(t.Context(), nativepeer.Change{RemoteMappingReady: true})
		path.reserveMappingOpportunity(clock.Now())
		refund, delay := path.reserveAttemptBudget(clock.Now(), wave, DefaultAttemptBudget)
		if refund == nil || delay != 0 {
			t.Fatalf("reserveAttemptBudget(attempt 0) = (%v, %s), want immediate ordinary reservation", refund != nil, delay)
		}
		if path.deferred == nil {
			t.Fatal("Attempt 1 mapping hint prematurely consumed deferred reservation")
		}
		refund(0)
		path.deferred.settle(false, 0)
		path.deferred = nil
	})
}

func TestConnectivityHintsSupersessionAndSettlement(t *testing.T) {
	t.Run("remote network switch during start supersedes pre-start remote mapping and preserves newer remote mapping", func(t *testing.T) {
		var h connectivityHints
		h.recordRemoteMapping()
		preStart := h.snapshot()

		h.recordRemoteNetwork()
		h.settleStarted(preStart, 1, 1)
		if flags := hintFlagsOf(h); !flags.remoteNetwork || flags.remoteMapping {
			t.Fatalf("after start-window remote switch = %+v, want remoteNetwork only", flags)
		}

		// A fresh remote mapping on the new remote network arrives during a later start.
		h.clear()
		h.recordRemoteMapping()
		preStart = h.snapshot()
		h.recordRemoteNetwork()
		h.recordRemoteMapping()
		h.settleStarted(preStart, 1, 1)
		if flags := hintFlagsOf(h); !flags.remoteNetwork || !flags.remoteMapping {
			t.Fatalf("after start-window remote switch + mapping = %+v, want both pending", flags)
		}
	})

	t.Run("same-generation local switch during start settles localNetwork while preserving newer local mapping", func(t *testing.T) {
		var h connectivityHints
		h.recordLocalMapping()
		preStart := h.snapshot()

		h.recordLocalNetwork(2)
		h.recordLocalMapping()
		h.settleStarted(preStart, 2, 2)
		if flags := hintFlagsOf(h); flags.localNetwork || !flags.localMapping {
			t.Fatalf("after same-gen switch + new local mapping = %+v, want localMapping only", flags)
		}
	})

	t.Run("clear consumes current generation while newer generation wakes again", func(t *testing.T) {
		var h connectivityHints
		h.recordLocalNetwork(2)
		h.recordRemoteMapping()
		h.recordRemoteNetwork()
		h.clear()
		if flags := hintFlagsOf(h); flags.any() {
			t.Fatalf("cleared gen 2 hints remained pending: %+v", flags)
		}
		h.recordLocalNetwork(3)
		if flags := hintFlagsOf(h); !flags.localNetwork {
			t.Fatalf("gen 3 after cleared gen 2 was not pending: %+v", flags)
		}
	})
}
