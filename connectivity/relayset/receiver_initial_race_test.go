package relayset

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

func startTestNetworkDemand(t *testing.T, lanes *transferlanes.Set) func() {
	t.Helper()
	geometry, err := content.NewFileGeometry(uint64(catalog.MinChunkSize), catalog.MinChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	var shareID catalog.ShareInstance
	var fileID catalog.FileID
	var revision content.FileRevision
	var leaseID content.LeaseID
	shareID[0], fileID[0], revision[0], leaseID[0] = 1, 2, 3, 4
	descriptor, err := content.NewFileRevisionDescriptor(shareID, fileID, revision, geometry, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	changed := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = lanes.Fetch(ctx, transferlanes.Request{
			Demand:   transferlanes.Demand{LeaseID: leaseID, Descriptor: descriptor, Index: 0},
			Validate: func(records.BlockRecord) error { return nil },
			Ready: func() transferlanes.CapacityReadiness {
				return transferlanes.CapacityReadiness{Kind: transferlanes.CapacityNetwork, Changed: changed}
			},
		})
	}()
	synctest.Wait()
	if got := lanes.SchedulingDemand().NetworkWaitingBytes; got == 0 {
		cancel()
		close(changed)
		<-done
		t.Fatal("failed to register network waiting demand on lane set")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			close(changed)
			<-done
		})
	}
}

// When relayA publishes the session while relayB is waiting for ServerHello,
// relayA immediately cancels sibling initial handshakes. relayB must abort
// without waiting for a server reply, close attempt 1 as superseded (no error),
// and remain parked in waitForDemand while idle.
func TestReceiverInitialRaceCancelsInFlightLoserAsSuperseded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const relayA = "http://127.0.0.1:18090"
		const relayB = "http://127.0.0.1:18091"
		sender, factory := newInMemoryLiveSender(t, relayA, relayB)

		var obsMu sync.Mutex
		var observations []ReceiverRecoveryObservation
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter: func(delay time.Duration) time.Duration { return delay },
			Observe: func(obs ReceiverRecoveryObservation) {
				obsMu.Lock()
				observations = append(observations, obs)
				obsMu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		relayBHelloSent := make(chan struct{})
		var relayBHelloOnce sync.Once
		var relayADials, relayBDials atomic.Int32
		var senderDone sync.WaitGroup

		set, err := recovery.Join(context.Background(), ReceiverConfig{
			Receiver: liveshare.ReceiverConfig{
				Capacity:   testReceiveCapacity(t),
				Capability: sender.Capability(),
			},
			Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
				endpoint, err := v2.NormalizeRelayEndpoint(cfg.RelayBaseURL)
				if err != nil {
					return nil, err
				}
				senderEnd, receiverEnd := newMemoryPipe()
				switch cfg.RelayBaseURL {
				case relayA:
					if relayADials.Add(1) == 1 {
						select {
						case <-relayBHelloSent:
						case <-ctx.Done():
							_ = senderEnd.Close()
							_ = receiverEnd.Close()
							return nil, ctx.Err()
						}
					}
					senderDone.Go(func() {
						admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
						if admitErr != nil {
							_ = senderEnd.Close()
							return
						}
						if admission.Session != nil {
							<-admission.Session.Done()
							admission.Session.Close()
						}
					})
				case relayB:
					if relayBDials.Add(1) == 1 {
						// Read ClientHello so relayB blocks in ReceiveHandshake waiting for
						// ServerHello, then hold without replying until relayB closes the pipe.
						senderDone.Go(func() {
							if _, ok := <-senderEnd.Recv(); ok {
								relayBHelloOnce.Do(func() { close(relayBHelloSent) })
							}
							for range senderEnd.Recv() {
							}
							_ = senderEnd.Close()
						})
					}
				}
				return &stagedCloseReceiverConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverEnd,
					endpoint:   endpoint,
					done:       make(chan struct{}),
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.Close()
			senderDone.Wait()
		}()

		runtime, _, err := set.WaitReady(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		// Advance virtual time well past retry backoff; while idle (no transfer demand),
		// relayB must remain parked in waitForDemand without redialing.
		time.Sleep(2 * receiverRetryDelay)
		synctest.Wait()

		wantSessionID := [16]byte(runtime.ProtocolSessionID())
		obsMu.Lock()
		var relayAConnected, relayBConnecting, relayBSuperseded int
		for _, obs := range observations {
			switch {
			case obs.Endpoint == relayA && obs.Phase == ReceiverRecoveryConnected:
				relayAConnected++
			case obs.Endpoint == relayB && obs.Phase == ReceiverRecoveryConnecting:
				relayBConnecting++
			case obs.Endpoint == relayB && obs.Phase == ReceiverRecoverySuperseded:
				relayBSuperseded++
				if obs.Attempt != 1 || obs.Err != nil || obs.Delay != 0 || obs.ProtocolSessionID != wantSessionID {
					t.Errorf("unexpected superseded observation: %+v (want attempt=1 err=nil delay=0 session=%x)", obs, wantSessionID)
				}
			case obs.Endpoint == relayB && (obs.Err != nil || obs.Phase == ReceiverRecoveryRetrying || obs.Phase == ReceiverRecoveryWaiting || obs.Phase == ReceiverRecoveryTerminal):
				t.Errorf("superseded relay reported as failure/retry: %+v", obs)
			}
		}
		obsMu.Unlock()

		if relayAConnected != 1 || relayBConnecting != 1 || relayBSuperseded != 1 {
			t.Fatalf("observations mismatch: relayA connected=%d relayB connecting=%d superseded=%d observations=%+v",
				relayAConnected, relayBConnecting, relayBSuperseded, observations)
		}
		if relayADials.Load() != 1 || relayBDials.Load() != 1 {
			t.Fatalf("dials while idle: relayA=%d relayB=%d, want 1 each", relayADials.Load(), relayBDials.Load())
		}
	})
}

// Even if a competing initial handshake finishes before observing initialCtx
// cancellation, publishInitial rejects it with errInitialHandshakeSuperseded.
func TestReceiverPublishInitialRejectsCompletedLoserWithSupersededSentinel(t *testing.T) {
	recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	receiver := &Receiver{
		ctx:     context.Background(),
		config:  ReceiverConfig{recovery: recovery},
		runtime: &receiversession.Runtime{},
		ready:   make(chan struct{}),
	}
	var lane admittedLane
	if err := receiver.publishInitial(context.Background(), &receiversession.Runtime{}, nil, nil, &lane); !errors.Is(err, errInitialHandshakeSuperseded) {
		t.Fatalf("publishInitial err = %v, want %v", err, errInitialHandshakeSuperseded)
	}
}

// After losing the initial race, relayB must not have its failure backoff
// poisoned: once transfer demand appears, a first real transient error uses the
// initial receiverRetryDelay (not 2x), and the following attempt attaches lane 2.
func TestReceiverSupersededRelayAttachesOnDemandWithUnpoisonedBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const relayA = "http://127.0.0.1:18092"
		const relayB = "http://127.0.0.1:18093"
		sender, factory := newInMemoryLiveSender(t, relayA, relayB)

		var obsMu sync.Mutex
		var observations []ReceiverRecoveryObservation
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter: func(delay time.Duration) time.Duration { return delay },
			Observe: func(obs ReceiverRecoveryObservation) {
				obsMu.Lock()
				observations = append(observations, obs)
				obsMu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		relayBHelloSent := make(chan struct{})
		var relayBHelloOnce sync.Once
		var relayBDials atomic.Int32
		var senderDone sync.WaitGroup

		admitOnSender := func(senderEnd *memoryPipeEnd) {
			senderDone.Go(func() {
				admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
				if admitErr != nil {
					_ = senderEnd.Close()
					return
				}
				if admission.Session != nil {
					<-admission.Session.Done()
					admission.Session.Close()
				}
			})
		}

		set, err := recovery.Join(context.Background(), ReceiverConfig{
			Receiver: liveshare.ReceiverConfig{
				Capacity:   testReceiveCapacity(t),
				Capability: sender.Capability(),
			},
			Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
				endpoint, err := v2.NormalizeRelayEndpoint(cfg.RelayBaseURL)
				if err != nil {
					return nil, err
				}
				switch cfg.RelayBaseURL {
				case relayA:
					select {
					case <-relayBHelloSent:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					senderEnd, receiverEnd := newMemoryPipe()
					admitOnSender(senderEnd)
					return &stagedCloseReceiverConnection{
						descriptor: sender.Registration().Descriptor,
						channel:    receiverEnd,
						endpoint:   endpoint,
						done:       make(chan struct{}),
					}, nil
				case relayB:
					switch relayBDials.Add(1) {
					case 1:
						senderEnd, receiverEnd := newMemoryPipe()
						senderDone.Go(func() {
							if _, ok := <-senderEnd.Recv(); ok {
								relayBHelloOnce.Do(func() { close(relayBHelloSent) })
							}
							for range senderEnd.Recv() {
							}
							_ = senderEnd.Close()
						})
						return &stagedCloseReceiverConnection{
							descriptor: sender.Registration().Descriptor,
							channel:    receiverEnd,
							endpoint:   endpoint,
							done:       make(chan struct{}),
						}, nil
					case 2:
						// First real transient failure on demand-driven attachment.
						return nil, &relayv2.RelayError{Code: v2.ErrorNotFound}
					default:
						senderEnd, receiverEnd := newMemoryPipe()
						admitOnSender(senderEnd)
						return &stagedCloseReceiverConnection{
							descriptor: sender.Registration().Descriptor,
							channel:    receiverEnd,
							endpoint:   endpoint,
							done:       make(chan struct{}),
						}, nil
					}
				default:
					return nil, errors.New("unexpected relay endpoint")
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.Close()
			senderDone.Wait()
		}()

		runtime, _, err := set.WaitReady(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		stopDemand := startTestNetworkDemand(t, runtime.LaneSet())
		defer stopDemand()

		// Wake waitForDemand -> dial 2 fails with ErrorNotFound -> first-failure
		// retry backoff must be receiverRetryDelay (250ms), not 2x -> dial 3 attaches.
		time.Sleep(receiverRetryDelay)
		synctest.Wait()
		if relayBDials.Load() != 2 {
			t.Fatalf("relayB dials after demand wakeup = %d, want 2", relayBDials.Load())
		}

		time.Sleep(receiverRetryDelay)
		synctest.Wait()
		if relayBDials.Load() != 3 {
			t.Fatalf("relayB dials after first-failure backoff = %d, want 3", relayBDials.Load())
		}
		if got := runtime.AttachedLanes(); got != 2 {
			t.Fatalf("attached lanes = %d, want 2", got)
		}

		obsMu.Lock()
		var supersededObs, retryObs, connectedObs []ReceiverRecoveryObservation
		for _, obs := range observations {
			if obs.Endpoint != relayB {
				continue
			}
			switch obs.Phase {
			case ReceiverRecoverySuperseded:
				supersededObs = append(supersededObs, obs)
			case ReceiverRecoveryRetrying:
				retryObs = append(retryObs, obs)
			case ReceiverRecoveryConnected:
				connectedObs = append(connectedObs, obs)
			}
		}
		obsMu.Unlock()

		if len(supersededObs) != 1 || supersededObs[0].Attempt != 1 || supersededObs[0].Err != nil {
			t.Fatalf("relayB superseded observations = %+v, want 1 clean attempt-1 observation", supersededObs)
		}
		if len(retryObs) != 1 || retryObs[0].Attempt != 2 || retryObs[0].Delay != receiverRetryDelay {
			t.Fatalf("relayB retrying observations = %+v, want 1 observation with attempt=2 delay=%s", retryObs, receiverRetryDelay)
		}
		var relayErr *relayv2.RelayError
		if !errors.As(retryObs[0].Err, &relayErr) || relayErr.Code != v2.ErrorNotFound {
			t.Fatalf("relayB retrying err = %v, want ErrorNotFound", retryObs[0].Err)
		}
		if len(connectedObs) != 1 || connectedObs[0].Attempt != 3 || connectedObs[0].ConnectionGeneration != 1 || !connectedObs[0].Recovered {
			t.Fatalf("relayB connected observations = %+v, want 1 recovered observation with attempt=3 generation=1", connectedObs)
		}
	})
}

type terminalOnCancelChannel struct {
	*memoryPipeEnd
	entered chan struct{}
	once    sync.Once
	err     error
}

func (c *terminalOnCancelChannel) Send(ctx context.Context, _ framechannel.Frame) error {
	c.once.Do(func() { close(c.entered) })
	<-ctx.Done()
	return c.err
}

type customChannelReceiverConnection struct {
	*stagedCloseReceiverConnection
	customChannel protocolsession.FrameChannel
}

func (c *customChannelReceiverConnection) Channel() protocolsession.FrameChannel {
	return c.customChannel
}

// A real terminal protocol error on relayB arriving after relayA has already
// won and canceled initialCtx must remain a terminal failure and disable relayB
// instead of being masked as superseded.
func TestReceiverInitialTerminalFailureIsNotMaskedAsSuperseded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const relayA = "http://127.0.0.1:18094"
		const relayB = "http://127.0.0.1:18095"
		sender, factory := newInMemoryLiveSender(t, relayA, relayB)

		var obsMu sync.Mutex
		var observations []ReceiverRecoveryObservation
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter: func(delay time.Duration) time.Duration { return delay },
			Observe: func(obs ReceiverRecoveryObservation) {
				obsMu.Lock()
				observations = append(observations, obs)
				obsMu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		relayBInHandshake := make(chan struct{})
		var senderDone sync.WaitGroup

		set, err := recovery.Join(context.Background(), ReceiverConfig{
			Receiver: liveshare.ReceiverConfig{
				Capacity:   testReceiveCapacity(t),
				Capability: sender.Capability(),
			},
			Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
				endpoint, err := v2.NormalizeRelayEndpoint(cfg.RelayBaseURL)
				if err != nil {
					return nil, err
				}
				senderEnd, receiverEnd := newMemoryPipe()
				switch cfg.RelayBaseURL {
				case relayA:
					select {
					case <-relayBInHandshake:
					case <-ctx.Done():
						_ = senderEnd.Close()
						_ = receiverEnd.Close()
						return nil, ctx.Err()
					}
					senderDone.Go(func() {
						admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
						if admitErr != nil {
							_ = senderEnd.Close()
							return
						}
						if admission.Session != nil {
							<-admission.Session.Done()
							admission.Session.Close()
						}
					})
					return &stagedCloseReceiverConnection{
						descriptor: sender.Registration().Descriptor,
						channel:    receiverEnd,
						endpoint:   endpoint,
						done:       make(chan struct{}),
					}, nil
				case relayB:
					_ = senderEnd.Close()
					return &customChannelReceiverConnection{
						stagedCloseReceiverConnection: &stagedCloseReceiverConnection{
							descriptor: sender.Registration().Descriptor,
							channel:    receiverEnd,
							endpoint:   endpoint,
							done:       make(chan struct{}),
						},
						customChannel: &terminalOnCancelChannel{
							memoryPipeEnd: receiverEnd,
							entered:       relayBInHandshake,
							err:           protocolsession.ErrServerHelloMalformed,
						},
					}, nil
				default:
					_ = senderEnd.Close()
					_ = receiverEnd.Close()
					return nil, errors.New("unexpected relay endpoint")
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.Close()
			senderDone.Wait()
		}()

		if _, _, err := set.WaitReady(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		obsMu.Lock()
		var terminalFound, supersededFound bool
		for _, obs := range observations {
			if obs.Endpoint != relayB {
				continue
			}
			if obs.Phase == ReceiverRecoveryTerminal && errors.Is(obs.Err, protocolsession.ErrServerHelloMalformed) {
				terminalFound = true
			}
			if obs.Phase == ReceiverRecoverySuperseded {
				supersededFound = true
			}
		}
		obsMu.Unlock()

		if !terminalFound || supersededFound {
			t.Fatalf("relayB observations: terminal=%v superseded=%v all=%+v", terminalFound, supersededFound, observations)
		}
		eligible, err := recovery.endpoints([]string{relayA, relayB})
		if err != nil || len(eligible) != 1 || eligible[0] != relayA {
			t.Fatalf("eligible endpoints = %v (err=%v), want [%s] only", eligible, err, relayA)
		}
	})
}

// A superseded relay that later attaches cleanly on demand (without any prior
// failure) must report Recovered=false so downstream observers do not treat a
// healthy first attachment as a failure recovery.
func TestReceiverSupersededCleanOnDemandAttachIsNotRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const relayA = "http://127.0.0.1:18096"
		const relayB = "http://127.0.0.1:18097"
		sender, factory := newInMemoryLiveSender(t, relayA, relayB)

		var obsMu sync.Mutex
		var observations []ReceiverRecoveryObservation
		recovery, err := NewReceiverRecovery(ReceiverRecoveryOptions{
			Jitter: func(delay time.Duration) time.Duration { return delay },
			Observe: func(obs ReceiverRecoveryObservation) {
				obsMu.Lock()
				observations = append(observations, obs)
				obsMu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		relayBHelloSent := make(chan struct{})
		var relayBHelloOnce sync.Once
		var relayBDials atomic.Int32
		var senderDone sync.WaitGroup

		admitOnSender := func(senderEnd *memoryPipeEnd) {
			senderDone.Go(func() {
				admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
				if admitErr != nil {
					_ = senderEnd.Close()
					return
				}
				if admission.Session != nil {
					<-admission.Session.Done()
					admission.Session.Close()
				}
			})
		}

		set, err := recovery.Join(context.Background(), ReceiverConfig{
			Receiver: liveshare.ReceiverConfig{
				Capacity:   testReceiveCapacity(t),
				Capability: sender.Capability(),
			},
			Dial: func(ctx context.Context, cfg relayv2.ReceiverConfig) (ReceiverConnection, error) {
				endpoint, err := v2.NormalizeRelayEndpoint(cfg.RelayBaseURL)
				if err != nil {
					return nil, err
				}
				senderEnd, receiverEnd := newMemoryPipe()
				switch cfg.RelayBaseURL {
				case relayA:
					select {
					case <-relayBHelloSent:
					case <-ctx.Done():
						_ = senderEnd.Close()
						_ = receiverEnd.Close()
						return nil, ctx.Err()
					}
					admitOnSender(senderEnd)
				case relayB:
					if relayBDials.Add(1) == 1 {
						senderDone.Go(func() {
							if _, ok := <-senderEnd.Recv(); ok {
								relayBHelloOnce.Do(func() { close(relayBHelloSent) })
							}
							for range senderEnd.Recv() {
							}
							_ = senderEnd.Close()
						})
					} else {
						admitOnSender(senderEnd)
					}
				default:
					_ = senderEnd.Close()
					_ = receiverEnd.Close()
					return nil, errors.New("unexpected relay endpoint")
				}
				return &stagedCloseReceiverConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverEnd,
					endpoint:   endpoint,
					done:       make(chan struct{}),
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			set.Close()
			senderDone.Wait()
		}()

		runtime, _, err := set.WaitReady(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		stopDemand := startTestNetworkDemand(t, runtime.LaneSet())
		defer stopDemand()

		time.Sleep(receiverRetryDelay)
		synctest.Wait()
		if got := runtime.AttachedLanes(); got != 2 {
			t.Fatalf("attached lanes = %d, want 2", got)
		}

		obsMu.Lock()
		var connectedObs []ReceiverRecoveryObservation
		for _, obs := range observations {
			if obs.Endpoint != relayB {
				continue
			}
			if obs.Phase == ReceiverRecoveryRetrying || obs.Phase == ReceiverRecoveryWaiting {
				t.Errorf("clean superseded relay emitted retry observation: %+v", obs)
			}
			if obs.Phase == ReceiverRecoveryConnected {
				connectedObs = append(connectedObs, obs)
			}
		}
		obsMu.Unlock()

		if len(connectedObs) != 1 || connectedObs[0].Attempt != 2 || connectedObs[0].ConnectionGeneration != 1 || connectedObs[0].Recovered {
			t.Fatalf("relayB connected observations = %+v, want 1 non-recovery observation with attempt=2 generation=1", connectedObs)
		}
	})
}

type scriptedCancelChannel struct {
	*memoryPipeEnd
	onSend func(ctx context.Context) error
}

func (c *scriptedCancelChannel) Send(ctx context.Context, _ framechannel.Frame) error {
	return c.onSend(ctx)
}

// handshakeCtx locks its first cancel cause: an attempt timeout expiring after
// supersession must not demote supersession into a failure, and an attempt
// timeout expiring before supersession must not be masked as superseded.
func TestReceiverInitialHandshakeCancelCausePrecedence(t *testing.T) {
	const relayURL = "http://127.0.0.1:18098"
	endpoint, err := v2.NormalizeRelayEndpoint(relayURL)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(t *testing.T, sender *liveshare.PreparedSender) *liveshare.PreparedReceiver {
		t.Helper()
		cfg := liveshare.ReceiverConfig{
			Capacity:         testReceiveCapacity(t),
			Capability:       sender.Capability(),
			DescriptorObject: sender.Registration().Descriptor,
		}
		prepared, err := liveshare.PrepareReceiver(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}

	t.Run("superseded before attempt timeout remains superseded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sender, _ := newInMemoryLiveSender(t, relayURL)
			lifetime, cancel := context.WithCancel(context.Background())
			defer cancel()
			initialCtx, cancelInitial := context.WithCancelCause(lifetime)
			defer cancelInitial(nil)
			receiver := &Receiver{
				ctx:           lifetime,
				cancel:        cancel,
				initialCtx:    initialCtx,
				cancelInitial: cancelInitial,
				ready:         make(chan struct{}),
			}
			attemptCtx, cancelAttempt := context.WithTimeout(lifetime, receiverAttemptTimeout)
			defer cancelAttempt()

			_, receiverEnd := newMemoryPipe()
			defer func() { _ = receiverEnd.Close() }()
			conn := &customChannelReceiverConnection{
				stagedCloseReceiverConnection: &stagedCloseReceiverConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverEnd,
					endpoint:   endpoint,
					done:       make(chan struct{}),
				},
				customChannel: &scriptedCancelChannel{
					memoryPipeEnd: receiverEnd,
					onSend: func(handshakeCtx context.Context) error {
						cancelInitial(errInitialHandshakeSuperseded)
						<-handshakeCtx.Done()
						// Expire the attempt deadline after supersession before Connect returns.
						time.Sleep(receiverAttemptTimeout)
						return handshakeCtx.Err()
					},
				},
			}
			var lane admittedLane
			err := receiver.connectInitial(attemptCtx, prepare(t, sender), conn, &lane)
			if !errors.Is(err, errInitialHandshakeSuperseded) {
				t.Fatalf("connectInitial err = %v, want %v", err, errInitialHandshakeSuperseded)
			}
		})
	})

	t.Run("attempt timeout before superseded remains deadline exceeded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sender, _ := newInMemoryLiveSender(t, relayURL)
			lifetime, cancel := context.WithCancel(context.Background())
			defer cancel()
			initialCtx, cancelInitial := context.WithCancelCause(lifetime)
			defer cancelInitial(nil)
			receiver := &Receiver{
				ctx:           lifetime,
				cancel:        cancel,
				initialCtx:    initialCtx,
				cancelInitial: cancelInitial,
				ready:         make(chan struct{}),
			}
			attemptCtx, cancelAttempt := context.WithTimeout(lifetime, receiverAttemptTimeout)
			defer cancelAttempt()

			_, receiverEnd := newMemoryPipe()
			defer func() { _ = receiverEnd.Close() }()
			conn := &customChannelReceiverConnection{
				stagedCloseReceiverConnection: &stagedCloseReceiverConnection{
					descriptor: sender.Registration().Descriptor,
					channel:    receiverEnd,
					endpoint:   endpoint,
					done:       make(chan struct{}),
				},
				customChannel: &scriptedCancelChannel{
					memoryPipeEnd: receiverEnd,
					onSend: func(handshakeCtx context.Context) error {
						time.Sleep(receiverAttemptTimeout)
						<-handshakeCtx.Done()
						cancelInitial(errInitialHandshakeSuperseded)
						return handshakeCtx.Err()
					},
				},
			}
			var lane admittedLane
			err := receiver.connectInitial(attemptCtx, prepare(t, sender), conn, &lane)
			if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errInitialHandshakeSuperseded) {
				t.Fatalf("connectInitial err = %v, want DeadlineExceeded (not superseded)", err)
			}
		})
	})

	t.Run("clean channel before ClientHello attaches directly when runtime is published", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sender, factory := newInMemoryLiveSender(t, relayURL)
			var senderDone sync.WaitGroup
			admitOnSender := func(senderEnd *memoryPipeEnd) {
				senderDone.Go(func() {
					admission, admitErr := factory.AdmitChannel(context.Background(), senderEnd)
					if admitErr != nil {
						_ = senderEnd.Close()
						return
					}
					if admission.Session != nil {
						<-admission.Session.Done()
						admission.Session.Close()
					}
				})
			}

			firstSenderEnd, firstReceiverEnd := newMemoryPipe()
			admitOnSender(firstSenderEnd)
			firstPrepared := prepare(t, sender)
			runtime, err := firstPrepared.Connect(context.Background(), firstReceiverEnd, transferlanes.RouteRelay)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				runtime.Close()
				firstPrepared.Close()
				_ = firstReceiverEnd.Close()
				senderDone.Wait()
			}()

			lifetime, cancel := context.WithCancel(context.Background())
			defer cancel()
			initialCtx, cancelInitial := context.WithCancelCause(lifetime)
			cancelInitial(errInitialHandshakeSuperseded)
			receiver := &Receiver{
				ctx:           lifetime,
				cancel:        cancel,
				initialCtx:    initialCtx,
				cancelInitial: cancelInitial,
				runtime:       runtime,
				ready:         make(chan struct{}),
			}

			secondSenderEnd, secondReceiverEnd := newMemoryPipe()
			admitOnSender(secondSenderEnd)
			defer func() { _ = secondReceiverEnd.Close() }()
			conn := &stagedCloseReceiverConnection{
				descriptor: sender.Registration().Descriptor,
				channel:    secondReceiverEnd,
				endpoint:   endpoint,
				done:       make(chan struct{}),
			}
			var lane admittedLane
			if err := receiver.connectInitial(lifetime, prepare(t, sender), conn, &lane); err != nil {
				t.Fatalf("connectInitial with published runtime err = %v, want direct lane attach", err)
			}
			if got := runtime.AttachedLanes(); got != 2 {
				t.Fatalf("attached lanes = %d, want 2", got)
			}
		})
	})
}
