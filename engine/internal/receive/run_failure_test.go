package receive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type failedOutputAuthority struct {
	bindErr, closeErr error
	closed            int
}

func (a *failedOutputAuthority) PrepareDestination(context.Context) error {
	return a.bindErr
}
func (a *failedOutputAuthority) SelectOperation(context.Context, transfer.SelectionSpec, receivecontract.OperationSelection) (OutputLookup, error) {
	panic("failed preparation performed selection")
}
func (a *failedOutputAuthority) DiscardMatching(context.Context, transfer.RecoveryMatch, func(transfer.CheckpointDiscard)) error {
	panic("failed preparation performed recovery")
}

func (a *failedOutputAuthority) Close() error { a.closed++; return a.closeErr }

func TestReceivePreparationRetainsCleanupFailureAndJoinsBeforeReturn(t *testing.T) {
	bindErr := errors.New("target revoked")
	closeErr := errors.New("output close failed")
	for _, test := range []struct {
		name       string
		factoryErr error
		bindErr    error
		want       error
	}{
		{"binding failure", nil, bindErr, bindErr},
		{"construction rollback", bindErr, nil, bindErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := &failedOutputAuthority{bindErr: test.bindErr, closeErr: closeErr}
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return output, test.factoryErr }), Destination: t.TempDir(), Diagnostics: testDiagnosticSink(t)}
			dialed := false
			result := Run(context.Background(), request, Dependencies{ReceiverDial: func(context.Context, relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
				dialed = true
				return nil, nil
			}})
			if dialed || output.closed != 1 || !errors.Is(result.Err, test.want) || errors.Is(result.Err, closeErr) ||
				!errors.Is(result.CleanupError, closeErr) || result.CleanupClass != task.FailureLocal ||
				result.Outcome != task.OutcomeFailed || !result.Settlement.Valid() {
				t.Fatalf("closed=%d dialed=%v result=%+v", output.closed, dialed, result)
			}
		})
	}
}
func TestReceiveCancellationCannotHideOutputCleanupFailure(t *testing.T) {
	cleanup := errors.New("output cleanup failed")
	output := &failedOutputAuthority{closeErr: cleanup}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := Run(ctx, Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return output, nil }), Destination: t.TempDir()}, Dependencies{})
	if result.Err != nil || !errors.Is(result.CleanupError, cleanup) || result.CleanupClass != task.FailureLocal ||
		result.FailureClass != task.FailureLocal || output.closed != 1 || result.Outcome != task.OutcomeFailed ||
		!result.Value.Recovery.NeedsInspection() || !result.Settlement.Valid() {
		t.Fatalf("closed=%d result=%+v", output.closed, result)
	}
}
func TestReceiveRejectsMissingAndMalformedOutputFactories(t *testing.T) {
	for _, factory := range []OutputFactory{nil, OutputFactoryFunc(nil), OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) { return nil, nil })} {
		result := Run(context.Background(), Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, Output: factory, Destination: t.TempDir()}, Dependencies{})
		if result.Outcome != task.OutcomeFailed || result.Err == nil {
			t.Fatalf("factory=%T result=%+v", factory, result)
		}
	}
}
func TestReceiveCleanupFailureRevokesNominalSuccessAndCancellation(t *testing.T) {
	cleanup := errors.New("authority close failed")
	for _, canceled := range []bool{false, true} {
		job := successfulJobResult(t)
		if canceled {
			job.Outcome = transfer.DirectTreeOutcomePaused
			job.TerminationInterruption = transfer.TransferInterruptionCanceled
			job.TerminationCause = context.Canceled
		}
		result, err := Settle(SettlementInput{Result: job, ContextError: context.Canceled, OutputCleanupError: cleanup})
		if err != nil || result.Outcome != task.OutcomeFailed || result.FailureClass != task.FailureLocal ||
			result.Err != nil || !errors.Is(result.CleanupError, cleanup) ||
			result.CleanupClass != task.FailureLocal || !result.Value.Recovery.NeedsInspection() ||
			!result.Settlement.Valid() {
			t.Fatalf("canceled=%v result=%+v err=%v", canceled, result, err)
		}
	}
}

func TestSettlePreservesPrimaryFailureOverCleanupErrorWhileRequiringInspection(t *testing.T) {
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	outputContract, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputContract)
	if err != nil {
		t.Fatal(err)
	}
	outputIO, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputStateIO)
	if err != nil {
		t.Fatal(err)
	}
	outputNoSpace, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}
	peerStop := peerSessionTerminalError(t, session.SessionStoppedCode)
	accessDenied := &relayv2.RelayError{Code: v2.ErrorAccessDenied}
	runtimeErr := errors.New("relay connection closed")
	cleanupErr := context.DeadlineExceeded

	for _, tc := range []struct {
		name               string
		input              func() SettlementInput
		wantClass          task.FailureClass
		checkFailure       func(t *testing.T, failure Failure)
		wantReason         RecoveryReason
		wantShareStop      ShareStopSource
		wantSourceDrift    SourceDriftState
		wantRetryAfterInsp bool
	}{
		{
			name:      "exhausted source drift",
			input:     func() SettlementInput { return pureSourceDrift(t) },
			wantClass: task.FailureSourceDrift,
			checkFailure: func(t *testing.T, failure Failure) {
				if !failure.Fault.SourceChanged() {
					t.Fatalf("failure = %+v, want SourceChanged fault", failure)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantSourceDrift:    SourceDriftExhausted,
			wantRetryAfterInsp: false,
		},
		{
			name: "terminal session transport keeps replacement access denied",
			input: func() SettlementInput {
				return SettlementInput{
					Result: transfer.JobResult{
						Outcome:          transfer.DirectTreeOutcomePaused,
						TerminationFault: sessionTransport,
					},
					ReplacementError: accessDenied,
				}
			},
			wantClass: task.FailureNetwork,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Fault != sessionTransport || !errors.Is(failure.ReplacementCause, accessDenied) {
					t.Fatalf("failure = %+v, want SessionTransport with AccessDenied", failure)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantRetryAfterInsp: true,
		},
		{
			name: "output no space keeps disk full over cleanup timeout",
			input: func() SettlementInput {
				return SettlementInput{Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: outputNoSpace,
				}}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Fault != outputNoSpace {
					t.Fatalf("failure = %+v, want OutputNoSpace", failure)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantRetryAfterInsp: true,
		},
		{
			name: "termination output contract stays non-retryable",
			input: func() SettlementInput {
				return SettlementInput{Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePartial,
					TerminationFault: outputContract,
				}}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Fault != outputContract {
					t.Fatalf("failure = %+v, want OutputContract", failure)
				}
			},
			wantReason:         RecoveryContractFailure,
			wantRetryAfterInsp: false,
		},
		{
			name: "settlement output contract stays non-retryable",
			input: func() SettlementInput {
				return SettlementInput{Result: transfer.JobResult{
					Outcome:         transfer.DirectTreeOutcomePaused,
					SettlementFault: outputContract,
				}}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Fault != outputContract {
					t.Fatalf("failure = %+v, want OutputContract", failure)
				}
			},
			wantReason:         RecoveryContractFailure,
			wantRetryAfterInsp: false,
		},
		{
			name: "dependency contract explained by sender stop promotes to share stopped",
			input: func() SettlementInput {
				return SettlementInput{
					Result: transfer.JobResult{
						Outcome:          transfer.DirectTreeOutcomePaused,
						TerminationFault: transferfault.DependencyContractFault(),
					},
					RuntimeError: peerStop,
				}
			},
			wantClass: task.FailureNetwork,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Code != FailureShareStopped {
					t.Fatalf("failure = %+v, want FailureShareStopped", failure)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantShareStop:      ShareStopSender,
			wantRetryAfterInsp: false,
		},
		{
			name: "local storage fault stays retryable after inspection",
			input: func() SettlementInput {
				return SettlementInput{Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: outputIO,
				}}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Fault != outputIO {
					t.Fatalf("failure = %+v, want OutputStateIO", failure)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantRetryAfterInsp: true,
		},
		{
			name: "destination collision keeps collision over cleanup timeout",
			input: func() SettlementInput {
				job := transfer.JobResult{Outcome: transfer.DirectTreeOutcomePartial}
				job.Progress.FileOutcomes.CollisionFiles = 1
				return SettlementInput{Result: job}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Local != LocalDestinationCollision {
					t.Fatalf("failure = %+v, want LocalDestinationCollision", failure)
				}
			},
			wantReason:         RecoveryCollision,
			wantRetryAfterInsp: true,
		},
		{
			name: "runtime network error without fault keeps network class over cleanup timeout",
			input: func() SettlementInput {
				return SettlementInput{
					Result:       transfer.JobResult{Outcome: transfer.DirectTreeOutcomeFailed},
					RuntimeError: runtimeErr,
				}
			},
			wantClass: task.FailureNetwork,
			checkFailure: func(t *testing.T, failure Failure) {
				if !errors.Is(failure, runtimeErr) {
					t.Fatalf("failure = %+v, want %v", failure, runtimeErr)
				}
			},
			wantReason:         RecoveryTransferFailure,
			wantRetryAfterInsp: true,
		},
		{
			name: "source omitted completion preserves omission primary alongside orthogonal cleanup failure",
			input: func() SettlementInput {
				job := successfulJobResult(t)
				job.Progress.SourceOmittedEntries = 1
				return SettlementInput{Result: job}
			},
			wantClass: task.FailureLocal,
			checkFailure: func(t *testing.T, failure Failure) {
				if failure.Local != LocalSourceOmitted {
					t.Fatalf("failure = %+v, want LocalSourceOmitted", failure)
				}
			},
			wantReason:         RecoverySourceOmitted,
			wantRetryAfterInsp: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.input()
			in.OutputCleanupError = cleanupErr
			settled, settleErr := Settle(in)
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			failure, ok := errors.AsType[Failure](settled.Err)
			rec := settled.Value.Recovery
			if !ok || settled.Outcome != task.OutcomeFailed || settled.FailureClass != tc.wantClass ||
				errors.Is(settled.Err, cleanupErr) || !errors.Is(settled.CleanupError, cleanupErr) ||
				settled.CleanupClass != task.FailureLocal || !settled.Settlement.Valid() ||
				rec.Reason != tc.wantReason || rec.ShareStop != tc.wantShareStop ||
				rec.SourceDrift != tc.wantSourceDrift || !rec.NeedsInspection() ||
				rec.Retryable() || rec.RetryableAfterInspection() != tc.wantRetryAfterInsp {
				t.Fatalf("settled=(outcome=%d class=%d cleanupClass=%d failure=%+v rec=%+v)",
					settled.Outcome, settled.FailureClass, settled.CleanupClass, failure, rec)
			}
			tc.checkFailure(t, failure)
		})
	}
}

func testDiagnosticSink(t *testing.T) diagnostics.Sink {
	t.Helper()
	stream, err := diagnostics.NewStream(256, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.Close() })
	return stream.Sink()
}

func TestReceiveRejectsNonCanonicalSelectionAsInvalidInputBeforeIO(t *testing.T) {
	for _, test := range []struct {
		name string
		only []string
	}{
		{"trailing slash", []string{"tree/"}},
		{"dot prefix", []string{"./tree"}},
		{"empty segment", []string{"tree//file.bin"}},
		{"absolute", []string{"/tree"}},
		{"canonical alias", []string{"tree", "tree/"}},
		{"non-normalized Unicode", []string{"cafe\u0301"}},
		{"duplicate", []string{"tree", "tree"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			created, dialed := false, false
			request := Request{Capability: link.Link{Suite: link.SuiteSenderAuthenticated}, Connectivity: ConnectivityRelayOnly, Only: test.only,
				Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) {
					created = true
					return &failedOutputAuthority{}, nil
				}), Destination: t.TempDir(), Diagnostics: testDiagnosticSink(t)}
			result := Run(context.Background(), request, Dependencies{ReceiverDial: func(context.Context, relayv2.ReceiverConfig) (relayset.ReceiverConnection, error) {
				dialed = true
				return nil, errors.New("invalid selection reached the relay")
			}})
			failure, classified := errors.AsType[Failure](result.Err)
			if created || dialed || !result.Value.Connectivity.Final || result.Outcome != task.OutcomeFailed || result.FailureClass != task.FailureUsage || !classified ||
				failure.Code != FailureInvalidInput || !errors.Is(result.Err, transfer.ErrInvalidSelectionRules) || result.Value.Recovery.Reason != RecoveryInvalidRequest {
				t.Fatalf("only=%q created=%v dialed=%v outcome=%d class=%d code=%d reason=%d err=%v", test.only, created, dialed,
					result.Outcome, result.FailureClass, failure.Code, result.Value.Recovery.Reason, result.Err)
			}
		})
	}
}

type fakeReceiveSleepInhibitor struct {
	err      error
	released int
}

func (f *fakeReceiveSleepInhibitor) InhibitSleep(string) (func(), error) {
	if f.err != nil {
		return nil, f.err
	}
	return func() { f.released++ }, nil
}

func TestRunWithSleepInhibitionRecordsDiagnosticTransitions(t *testing.T) {
	t.Run("acquire failure is recorded without blocking transfer", func(t *testing.T) {
		stream, err := diagnostics.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		inhibitor := &fakeReceiveSleepInhibitor{err: errors.New("os assertion unavailable")}
		expected := transfer.JobResult{Outcome: transfer.DirectTreeOutcomeSuccess}

		got := runWithSleepInhibition(inhibitor, stream.Sink(), func() transfer.JobResult { return expected })
		stream.Close()

		if got.Outcome != expected.Outcome {
			t.Fatalf("outcome = %v, want %v", got.Outcome, expected.Outcome)
		}
		var records []diagnostics.Record
		for rec := range stream.Records() {
			if rec.Name() == "receive_sleep_inhibit" {
				records = append(records, rec)
			}
		}
		if len(records) != 1 ||
			records[0].Payload().Get("transition").Text() != "acquire_failed" ||
			records[0].Payload().Get("failure").Text() != "os assertion unavailable" {
			t.Fatalf("unexpected sleep inhibit diagnostics: %+v", records)
		}
	})

	t.Run("acquired and released transitions wrap transfer execution", func(t *testing.T) {
		stream, err := diagnostics.NewStream(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		inhibitor := &fakeReceiveSleepInhibitor{}
		expected := transfer.JobResult{Outcome: transfer.DirectTreeOutcomeSuccess}

		got := runWithSleepInhibition(inhibitor, stream.Sink(), func() transfer.JobResult {
			if inhibitor.released != 0 {
				t.Fatal("sleep inhibition released before transfer completed")
			}
			return expected
		})
		stream.Close()

		if got.Outcome != expected.Outcome || inhibitor.released != 1 {
			t.Fatalf("outcome=%v released=%d", got.Outcome, inhibitor.released)
		}
		var transitions []string
		var releaseReason string
		for rec := range stream.Records() {
			if rec.Name() == "receive_sleep_inhibit" {
				transitions = append(transitions, rec.Payload().Get("transition").Text())
				if reason := rec.Payload().Get("reason"); reason.Present() {
					releaseReason = reason.Text()
				}
			}
		}
		if len(transitions) != 2 || transitions[0] != "acquired" || transitions[1] != "released" || releaseReason != "transfer_finished" {
			t.Fatalf("transitions=%v releaseReason=%q", transitions, releaseReason)
		}
	})

	t.Run("disabled sink ignores acquire failure without blocking transfer", func(t *testing.T) {
		inhibitor := &fakeReceiveSleepInhibitor{err: errors.New("denied")}
		expected := transfer.JobResult{Outcome: transfer.DirectTreeOutcomeSuccess}
		got := runWithSleepInhibition(inhibitor, diagnostics.Sink{}, func() transfer.JobResult { return expected })
		if got.Outcome != expected.Outcome {
			t.Fatalf("outcome = %v, want %v", got.Outcome, expected.Outcome)
		}
	})
}

type scriptedReceiveRelaySocket struct {
	reads  chan []byte
	writes chan []byte
	done   chan struct{}
	once   sync.Once
}

func newScriptedReceiveRelaySocket() *scriptedReceiveRelaySocket {
	return &scriptedReceiveRelaySocket{
		reads:  make(chan []byte, 16),
		writes: make(chan []byte, 16),
		done:   make(chan struct{}),
	}
}

func (s *scriptedReceiveRelaySocket) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-s.done:
		return 0, nil, websocket.CloseError{Code: websocket.StatusNormalClosure}
	case frame := <-s.reads:
		return websocket.MessageBinary, bytes.Clone(frame), nil
	}
}

func (s *scriptedReceiveRelaySocket) Write(ctx context.Context, _ websocket.MessageType, data []byte) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return io.ErrClosedPipe
	case s.writes <- bytes.Clone(data):
		return nil
	}
}

func (s *scriptedReceiveRelaySocket) Close(websocket.StatusCode, string) error {
	return s.CloseNow()
}

func (s *scriptedReceiveRelaySocket) CloseNow() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func (*scriptedReceiveRelaySocket) SetReadLimit(int64) {}

func TestReceiverTerminationErrorsPreserveSessionRetirementAcrossTeardown(t *testing.T) {
	socket := newScriptedReceiveRelaySocket()
	var shareID v2.ShareID
	shareID[0] = 4
	var sessionID v2.RelaySessionID
	sessionID[0] = 6

	delivery, err := (v2.DescriptorDelivery{RelaySessionID: sessionID, Object: []byte("descriptor")}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.reads <- delivery

	conn, err := relayset.DialReceiver(context.Background(), relayv2.ReceiverConfig{
		RelayBaseURL: "https://relay.example",
		ShareID:      shareID,
		Dial: relayv2.DialOptions{
			SocketDialer: func(context.Context, string, http.Header) (relayv2.BinarySocket, error) {
				return socket, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	notice, err := (v2.SettlementNotice{RelaySessionID: sessionID}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	socket.reads <- notice
	for range conn.Channel().Recv() {
	}

	assertRetiredSettlement := func(stage string) {
		t.Helper()
		runtimeErr, connectionErr := receiverTerminationErrors(nil, conn)
		if !errors.Is(connectionErr, relayv2.ErrSessionRetired) {
			t.Fatalf("%s: connectionErr = %v, want %v", stage, connectionErr, relayv2.ErrSessionRetired)
		}
		if reason := getSettlementStopReason(nil, nil, runtimeErr, connectionErr); reason != ReceiverLocalStopRuntimeSessionFailure {
			t.Fatalf("%s: stop reason = %v, want %v", stage, reason, ReceiverLocalStopRuntimeSessionFailure)
		}
		settled, settleErr := Settle(SettlementInput{
			Result:          transfer.JobResult{Outcome: transfer.DirectTreeOutcomePaused},
			ConnectionError: connectionErr,
		})
		if settleErr != nil {
			t.Fatalf("%s: Settle error = %v", stage, settleErr)
		}
		if settled.FailureClass != task.FailureNetwork || !errors.Is(settled.Err, relayv2.ErrSessionRetired) {
			t.Fatalf("%s: settled = %+v, want network failure wrapping ErrSessionRetired", stage, settled)
		}
	}

	// Before socket teardown completes (SettlementNotice beat WS close).
	select {
	case <-conn.Done():
		t.Fatal("expected underlying socket to remain open before relay close")
	default:
	}
	assertRetiredSettlement("before socket close")

	// After normal relay WebSocket closure following settlement.
	_ = socket.Close(websocket.StatusNormalClosure, "")
	<-conn.Done()
	assertRetiredSettlement("after normal socket close")
}

func TestFinishAttachedAttemptEnrichesPreparationFailures(t *testing.T) {
	capLink := validSessionCapability(t)
	sessionTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}
	newTestRunner := func() *runner {
		return &runner{clock: systemClock{now: time.Now}}
	}
	newAttachedLease := func(t *testing.T, s *Session) *ContentLease {
		t.Helper()
		s.attached.Add(1)
		s.mu.Lock()
		s.contentLeases++
		s.mu.Unlock()
		return &ContentLease{session: s}
	}

	t.Run("teardown cancel with replacement share stop settles as ShareStopRelays", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		s.recordReplacementError(relayset.ErrReceiverShareStopped)
		lease := newAttachedLease(t, s)

		obs := newObservation(task.Control{}, false, nil)
		step := obs.fail(stepLocalFailure, context.Canceled)
		completed := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), lease, true, obs, nil, step,
		).settle(settlementExtraCleanup{})
		failure, ok := errors.AsType[Failure](completed.Err)
		if !ok || failure.Code != FailureShareStopped || completed.FailureClass != task.FailureNetwork ||
			completed.Value.Recovery.ShareStop != ShareStopRelays || completed.Value.Recovery.Retryable() {
			t.Fatalf("completed = %+v (failure=%+v)", completed, failure)
		}
		s.mu.Lock()
		leases := s.contentLeases
		s.mu.Unlock()
		if leases != 0 {
			t.Fatalf("contentLeases = %d, want 0 after finishAttachedAttempt", leases)
		}
	})

	t.Run("boundary replacement failure preserves ReplacementCause", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		waitExpired := errors.Join(relayset.ErrReceiverWaitExpired, &relayv2.RelayError{Code: v2.ErrorNotFound})
		s.recordReplacementError(waitExpired)
		lease := newAttachedLease(t, s)

		obs := newObservation(task.Control{}, false, nil)
		step := obs.fail(stepNetworkFailure, transferfault.Wrap(sessionTransport, waitExpired))
		completed := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), lease, true, obs, nil, step,
		).settle(settlementExtraCleanup{})
		failure, ok := errors.AsType[Failure](completed.Err)
		if !ok || failure.Fault != sessionTransport || failure.ReplacementCause != waitExpired ||
			completed.FailureClass != task.FailureNetwork {
			t.Fatalf("completed = %+v (failure=%+v)", completed, failure)
		}
	})

	t.Run("p2p-only admission failure settles as FailurePeerStopped network error", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityP2POnly}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		plan, err := ConnectivityP2POnly.receiverPlan()
		if err != nil {
			t.Fatal(err)
		}
		admission, err := newReceiverContentAdmission(plan, nil, receiverAdmissionHooks{})
		if err != nil {
			t.Fatal(err)
		}
		if err := admission.ObservePeer(receiverPeerFailed); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.activeExecution = &getTransferExecution{admission: admission}
		s.mu.Unlock()
		lease := newAttachedLease(t, s)

		obs := newObservation(task.Control{}, false, nil)
		step := obs.fail(stepLocalFailure, session.ErrRuntimeClosed)
		completed := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), lease, true, obs, nil, step,
		).settle(settlementExtraCleanup{})
		failure, ok := errors.AsType[Failure](completed.Err)
		if !ok || failure.Code != FailurePeerStopped || completed.FailureClass != task.FailureNetwork ||
			!errors.Is(completed.Err, errReceiverP2PPathUnavailable) {
			t.Fatalf("completed = %+v (failure=%+v)", completed, failure)
		}
	})

	t.Run("failed AcquireContent inherits session replacement failure without leaking into output binding", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		accessDenied := &relayv2.RelayError{Code: v2.ErrorAccessDenied}
		s.recordReplacementError(accessDenied)

		// AcquireContent failed after Session replacement failure: ReplacementCause preserved.
		acquireObs := newObservation(task.Control{}, false, nil)
		acquireStep := acquireObs.fail(stepNetworkFailure, transferfault.Wrap(sessionTransport, accessDenied))
		acquired := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), nil, true, acquireObs, nil, acquireStep,
		).settle(settlementExtraCleanup{})
		acquireFailure, ok := errors.AsType[Failure](acquired.Err)
		if !ok || acquireFailure.Fault != sessionTransport || acquireFailure.ReplacementCause != accessDenied ||
			acquired.FailureClass != task.FailureNetwork {
			t.Fatalf("acquire failure = %+v (failure=%+v)", acquired, acquireFailure)
		}

		// prepareGetOutput failed before AcquireContent: session replacement error must not leak.
		outputErr := errors.New("destination read-only")
		outputObs := newObservation(task.Control{}, false, nil)
		outputStep := outputObs.failDestination(stepLocalFailure, "C:/out", outputErr)
		outputFailed := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), nil, false, outputObs, nil, outputStep,
		).settle(settlementExtraCleanup{})
		outputFailure, ok := errors.AsType[Failure](outputFailed.Err)
		if !ok || outputFailed.FailureClass != task.FailureLocal || outputFailure.ReplacementCause != nil ||
			errors.Is(outputFailed.Err, accessDenied) || !errors.Is(outputFailed.Err, outputErr) {
			t.Fatalf("output binding failure = %+v (failure=%+v)", outputFailed, outputFailure)
		}
		if acquired.Value.Connectivity != (downloadmetrics.Snapshot{}) || outputFailed.Value.Connectivity != (downloadmetrics.Snapshot{}) {
			t.Fatalf("attached failure connectivity must stay zero, got acquired=%+v outputFailed=%+v",
				acquired.Value.Connectivity, outputFailed.Value.Connectivity)
		}
	})

	t.Run("settled attached attempt leaves Connectivity zero rather than falsely finalized", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		treeSettlement, err := transfer.NewDirectTreeSettlement(transfer.DirectTreeSettlementSuccess)
		if err != nil {
			t.Fatal(err)
		}
		lease := newAttachedLease(t, s)
		obs := newObservation(task.Control{}, false, nil)
		completed := finishAttachedAttempt(
			context.Background(), newTestRunner(), preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), lease, true, obs, &SettlementInput{
				Result: transfer.JobResult{
					Outcome:    transfer.DirectTreeOutcomeSuccess,
					Settlement: treeSettlement,
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery:     transfer.DiscoveryComplete,
						CountersExact: true,
					},
				},
				Destination: "C:/out",
			}, stepReady,
		).settle(settlementExtraCleanup{})
		if completed.Outcome != task.OutcomeSuccess {
			t.Fatalf("completed = %+v, want OutcomeSuccess", completed)
		}
		if completed.Value.Connectivity != (downloadmetrics.Snapshot{}) {
			t.Fatalf("settled attached connectivity = %+v, want zero snapshot", completed.Value.Connectivity)
		}
	})

	t.Run("attached output preparation rollback preserves orthogonal CleanupError", func(t *testing.T) {
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		bindErr := errors.New("destination revoked")
		closeErr := errors.New("authority close failed")
		authority := &failedOutputAuthority{bindErr: bindErr, closeErr: closeErr}

		result := Run(context.Background(), Request{
			Capability:   capLink,
			Session:      s,
			Connectivity: ConnectivityAuto,
			Output: OutputFactoryFunc(func(OutputConfig) (OutputAuthority, error) {
				return authority, nil
			}),
			Destination: t.TempDir(),
		}, Dependencies{})
		if authority.closed != 1 || result.Outcome != task.OutcomeFailed || result.FailureClass != task.FailureLocal ||
			!errors.Is(result.Err, bindErr) || errors.Is(result.Err, closeErr) ||
			!errors.Is(result.CleanupError, closeErr) || result.CleanupClass != task.FailureLocal ||
			!result.Value.Recovery.NeedsInspection() || !result.Settlement.Valid() {
			t.Fatalf("attached bind+close failure = %+v (closed=%d)", result, authority.closed)
		}
	})
}

func TestInvalidSettlementInputSettlesAsContractFailure(t *testing.T) {
	newInvalid := func() *SettlementInput {
		return &SettlementInput{
			Result: transfer.JobResult{
				Outcome:                transfer.DirectTreeOutcomePartial,
				SelectionFailureReason: transfer.SelectionFailureReason(99),
			},
		}
	}

	t.Run("standalone finishAttempt", func(t *testing.T) {
		active := &receiveOperation{
			runner:      &runner{clock: systemClock{now: time.Now}},
			observation: newObservation(task.Control{}, false, nil),
			metrics:     downloadmetrics.Prepare(time.Now),
		}
		completed := active.finishAttempt(context.Background(), newInvalid(), stepReady, time.Now()).settle(settlementExtraCleanup{})
		rec := completed.Value.Recovery
		if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			!errors.Is(completed.Err, ErrInvalidResult) ||
			rec.Reason != RecoveryContractFailure || !rec.NeedsInspection() ||
			rec.Retryable() || rec.RetryableAfterInspection() {
			t.Fatalf("standalone invalid settlement = %+v", completed)
		}
	})

	t.Run("attached finishAttachedAttempt", func(t *testing.T) {
		capLink := validSessionCapability(t)
		s, err := NewSession(SessionRequest{Capability: capLink, Connectivity: ConnectivityAuto}, Dependencies{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.cancel()
		obs := newObservation(task.Control{}, false, nil)
		completed := finishAttachedAttempt(
			context.Background(), &runner{clock: systemClock{now: time.Now}},
			preparedRequest{session: s, outDir: "C:/out"},
			time.Now(), nil, false, obs, newInvalid(), stepReady,
		).settle(settlementExtraCleanup{})
		rec := completed.Value.Recovery
		if completed.Outcome != task.OutcomeFailed || completed.FailureClass != task.FailureLocal ||
			!errors.Is(completed.Err, ErrInvalidResult) ||
			rec.Reason != RecoveryContractFailure || !rec.NeedsInspection() ||
			rec.Retryable() || rec.RetryableAfterInspection() {
			t.Fatalf("attached invalid settlement = %+v", completed)
		}
	})
}
