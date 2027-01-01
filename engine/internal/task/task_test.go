package task

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/observationstream"
)

type detail struct{ Value int }

func (detail) EngineEvent() {}

func testConfig(run func(context.Context, Control) Completion[int]) Config[int] {
	return Config[int]{
		ID: "operation", Now: func() time.Time { return time.Unix(100, 0) },
		Random: bytes.NewReader([]byte{1}), CleanupTimeout: time.Minute,
		ObservationCapacity: 4, Run: run,
	}
}

func TestRunningDecisionRejectsStopParentCancellationAndCompletion(t *testing.T) {
	for _, end := range []string{"stop", "parent", "finish"} {
		t.Run(end, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered := make(chan Control, 1)
			finish := make(chan struct{})
			current, err := Start(parent, testConfig(func(ctx context.Context, c Control) Completion[int] {
				entered <- c
				select {
				case <-finish:
				case <-ctx.Done():
				}
				return Completion[int]{Outcome: OutcomeSuccess}
			}))
			if err != nil {
				t.Fatal(err)
			}
			control := <-entered
			var count int
			decide := func() { count++ }
			if !control.WhileRunning(decide) || count != 1 {
				t.Fatal("running task refused a decision")
			}
			switch end {
			case "stop":
				current.Stop(ShareStopped)
			case "parent":
				cancel()
			case "finish":
				close(finish)
				<-current.Done()
			}
			if control.WhileRunning(decide) || count != 1 {
				t.Fatal("task accepted a late decision")
			}
			<-current.Done()
		})
	}
}

func TestWaitAndObservationDetachmentDoNotCancelExecution(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	current, err := Start(context.Background(), testConfig(func(ctx context.Context, control Control) Completion[int] {
		close(entered)
		<-release
		if ctx.Err() != nil {
			return Completion[int]{Outcome: OutcomeCancelled, Err: ctx.Err()}
		}
		return Completion[int]{Value: 42, Outcome: OutcomeSuccess}
	}))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := current.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v", err)
	}
	if current.State() != Running || current.ID() != "operation" {
		t.Fatal("detaching changed execution")
	}
	close(release)
	result, err := current.Wait(context.Background())
	if err != nil || result.Value != 42 || result.Err != nil || result.StopReason != NoStop {
		t.Fatalf("result = %+v, %v", result, err)
	}
	current.Cancel()
	if current.State() != Finished {
		t.Fatal("completed task was cancelled")
	}
	if again, err := current.Wait(ctx); err != nil || again.Value != 42 {
		t.Fatalf("durable result = %+v, %v", again, err)
	}
}

func TestStopCausesAndCleanupAreIndependent(t *testing.T) {
	for _, reason := range []StopReason{Cancelled, ShareStopped, ShareIdleExpired, ApplicationClosed} {
		t.Run(reason.cause().Error(), func(t *testing.T) {
			observed := make(chan StopReason, 1)
			cleaning := make(chan bool, 1)
			release := make(chan struct{})
			cleanupErr := errors.New("cleanup failed")
			current, err := Start(context.Background(), testConfig(func(ctx context.Context, control Control) Completion[int] {
				<-ctx.Done()
				control.Stop(ShareIdleExpired)
				observed <- Reason(ctx)
				cleanup, cancel := control.CleanupContext()
				defer cancel()
				_, deadline := cleanup.Deadline()
				cleaning <- cleanup.Err() == nil && deadline
				<-release
				return Completion[int]{
					Outcome:      OutcomeFailed,
					FailureClass: FailureLocal,
					Err:          context.Cause(ctx),
					CleanupError: cleanupErr,
					CleanupClass: FailureLocal,
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			current.Stop(NoStop)
			if current.State() != Running {
				t.Fatal("invalid stop changed state")
			}
			current.Stop(reason)
			current.Cancel()
			if got := <-observed; got != reason {
				t.Fatalf("reason = %v", got)
			}
			if !<-cleaning {
				t.Fatal("cleanup inherited cancellation or lacked deadline")
			}
			select {
			case <-current.Done():
				t.Fatal("finished before cleanup")
			default:
			}
			close(release)
			result, err := current.Wait(context.Background())
			if err != nil || result.StopReason != reason || !errors.Is(result.Err, reason.cause()) || errors.Is(result.Err, cleanupErr) || !errors.Is(result.CleanupError, cleanupErr) || result.CleanupClass != FailureLocal {
				t.Fatalf("result = %+v, %v", result, err)
			}
			var states []State
			for item := range current.Observations() {
				if item.TaskID != current.ID() || !item.At.Equal(time.Unix(100, 0)) {
					t.Fatalf("bad envelope: %+v", item)
				}
				if lifecycle, ok := item.Event.(Lifecycle); ok {
					states = append(states, lifecycle.State)
				}
			}
			if len(states) != 3 || states[0] != Running || states[1] != Stopping || states[2] != Finished {
				t.Fatalf("states = %v", states)
			}
		})
	}
}

func TestParentDeadlineRetainsCauseForInterruptedWork(t *testing.T) {
	parent, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	current, err := Start(parent, testConfig(func(ctx context.Context, _ Control) Completion[int] {
		<-ctx.Done()
		return Completion[int]{Outcome: OutcomeCancelled, Err: context.Cause(ctx)}
	}))
	if err != nil {
		t.Fatal(err)
	}
	result, err := current.Wait(t.Context())
	if err != nil || result.StopReason != Cancelled || !errors.Is(result.Err, context.DeadlineExceeded) {
		t.Fatalf("result = %+v, %v", result, err)
	}
}

func TestParentCancellationCarriesValuesButCleanupOutlivesParent(t *testing.T) {
	type key struct{}
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "trace"))
	current, err := Start(parent, testConfig(func(ctx context.Context, control Control) Completion[int] {
		<-ctx.Done()
		cleanup, cleanupCancel := control.CleanupContext()
		defer cleanupCancel()
		if ctx.Value(key{}) != "trace" || cleanup.Value(key{}) != "trace" || cleanup.Err() != nil {
			return Completion[int]{Outcome: OutcomeFailed, FailureClass: FailureLocal, Err: errors.New("lost trace values or inherited cancellation")}
		}
		return Completion[int]{Value: int(Reason(ctx)), Outcome: OutcomeCancelled}
	}))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	result, err := current.Wait(context.Background())
	if err != nil || result.Err != nil || result.Value != int(Cancelled) || result.StopReason != Cancelled {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if Reason(context.Background()) != NoStop {
		t.Fatal("live context has stop reason")
	}
	if Reason(parent) != Cancelled {
		t.Fatal("foreign cancellation has no cancellation reason")
	}
}

func TestUndrainedObservationsRemainBoundedAndFinalResultIsDurable(t *testing.T) {
	config := testConfig(func(_ context.Context, control Control) Completion[int] {
		if control.Emit(nil) {
			return Completion[int]{Outcome: OutcomeFailed, FailureClass: FailureLocal, Err: errors.New("accepted nil event")}
		}
		for i := range 1000 {
			control.Emit(detail{Value: i})
		}
		return Completion[int]{Value: 7, Outcome: OutcomeSuccess}
	})
	config.ObservationCapacity = 2
	completed := make(chan error, 1)
	config.Completed = func(err error) { completed <- err }
	current, err := Start(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	result, err := current.Wait(context.Background())
	if err != nil || result.Value != 7 || result.Err != nil {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if result.Observations != (observationstream.Completion{Enqueued: 2, CapacityDropped: 1000}) {
		t.Fatalf("queue completion = %+v", result.Observations)
	}
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	count := 0
	for range current.Observations() {
		count++
	}
	if count != 2 {
		t.Fatalf("retained = %d", count)
	}
}

func TestStartRejectsInvalidConfiguration(t *testing.T) {
	run := func(context.Context, Control) Completion[int] { return Completion[int]{} }
	for _, change := range []func(*Config[int]){
		func(config *Config[int]) { config.ID = "" },
		func(config *Config[int]) { config.Now = nil },
		func(config *Config[int]) { config.Random = nil },
		func(config *Config[int]) { config.CleanupTimeout = 0 },
		func(config *Config[int]) { config.Run = nil },
		func(config *Config[int]) { config.ObservationCapacity = 0 },
	} {
		config := testConfig(run)
		change(&config)
		if _, err := Start(context.Background(), config); err == nil {
			t.Fatal("accepted invalid config")
		}
	}
	var nilContext context.Context
	if _, err := Start(nilContext, testConfig(run)); err == nil {
		t.Fatal("accepted nil context")
	}
}

func TestSettlementIsIdenticalForWaitAndLifecycleObservers(t *testing.T) {
	cause, cleanupErr := errors.New("workflow failed"), errors.New("cleanup failed")
	for _, settlement := range []Settlement{
		{Outcome: OutcomeSuccess},
		{Outcome: OutcomeSuccess, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeSuccess, CleanupError: cleanupErr, CleanupClass: FailureNetwork},
		{Outcome: OutcomePartial, FailureClass: FailureLocal, Err: cause},
		{Outcome: OutcomePartial, FailureClass: FailureLocal, Err: cause, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomePaused, FailureClass: FailureNetwork, Err: cause},
		{Outcome: OutcomePaused, FailureClass: FailureNetwork, Err: cause, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeCancelled},
		{Outcome: OutcomeCancelled, Err: context.Canceled},
		{Outcome: OutcomeCancelled, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeCancelled, Err: context.Canceled, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeStopped},
		{Outcome: OutcomeStopped, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeFailed, FailureClass: FailureUsage, Err: cause},
		{Outcome: OutcomePartial, FailureClass: FailureSourceDrift, Err: cause},
		{Outcome: OutcomeFailed, FailureClass: FailureNetwork, Err: cause, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeFailed, FailureClass: FailureLocal, CleanupError: cleanupErr, CleanupClass: FailureLocal},
		{Outcome: OutcomeFailed, FailureClass: FailureNetwork, CleanupError: cleanupErr, CleanupClass: FailureNetwork},
	} {
		completedCh := make(chan error, 1)
		cfg := testConfig(func(context.Context, Control) Completion[int] {
			return Completion[int]{Value: 42, Settlement: settlement}
		})
		cfg.Completed = func(localCleanupErr error) { completedCh <- localCleanupErr }
		current, err := Start(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		result, err := current.Wait(context.Background())
		if err != nil || result.Settlement != settlement || result.Value != 42 || !result.Settlement.Valid() {
			t.Fatalf("settlement changed: want=%+v result=%+v wait=%v", settlement, result, err)
		}
		wantHeadline := settlement.Err
		if wantHeadline == nil && settlement.Outcome == OutcomeFailed {
			wantHeadline = settlement.CleanupError
		}
		if result.PrimaryOrCleanupError() != wantHeadline {
			t.Fatalf("PrimaryOrCleanupError() = %v, want %v (settlement=%+v)", result.PrimaryOrCleanupError(), wantHeadline, settlement)
		}
		var wantLocalCleanup error
		if settlement.CleanupError != nil && settlement.CleanupClass != FailureNetwork {
			wantLocalCleanup = settlement.CleanupError
		}
		if gotLocalCleanup := <-completedCh; gotLocalCleanup != wantLocalCleanup {
			t.Fatalf("Completed localCleanupErr = %v, want %v (settlement=%+v)", gotLocalCleanup, wantLocalCleanup, settlement)
		}
		finished := 0
		for observation := range current.Observations() {
			lifecycle := observation.Event.(Lifecycle)
			if lifecycle.State == Finished {
				finished++
				if lifecycle.Settlement != result.Settlement {
					t.Fatalf("observers disagree: lifecycle=%+v result=%+v", lifecycle, result)
				}
			} else if lifecycle.Settlement != (Settlement{}) {
				t.Fatal("running task advertised a terminal result")
			}
		}
		if finished != 1 {
			t.Fatalf("finished observations = %d", finished)
		}
	}
}

func TestInvalidSettlementCannotLookSuccessful(t *testing.T) {
	cause := errors.New("retained diagnostic")
	cleanup := errors.New("release failed")
	for _, settlement := range []Settlement{
		{},
		{Outcome: Outcome(255)},
		{Outcome: OutcomeFailed, FailureClass: FailureClass(255), Err: cause},
		{Outcome: OutcomeSuccess, Err: cause},
		{Outcome: OutcomeSuccess, FailureClass: FailureLocal},
		{Outcome: OutcomeSuccess, FailureClass: FailureLocal, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomeStopped, Err: cause},
		{Outcome: OutcomeStopped, FailureClass: FailureLocal, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomeCancelled, FailureClass: FailureLocal},
		{Outcome: OutcomeCancelled, FailureClass: FailureLocal, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomePartial, FailureClass: FailureLocal},
		{Outcome: OutcomePartial, FailureClass: FailureLocal, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomePaused, FailureClass: FailureLocal, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomeFailed, FailureClass: FailureNone, Err: cause},
		{Outcome: OutcomeFailed, FailureClass: FailureUsage},
		{Outcome: OutcomeSuccess, CleanupError: cleanup},
		{Outcome: OutcomePaused, FailureClass: FailureLocal, Err: cause, CleanupError: cleanup},
		{Outcome: OutcomeCancelled, CleanupError: cleanup},
		{Outcome: OutcomeFailed, FailureClass: FailureLocal, Err: cause, CleanupError: cleanup},
		{Outcome: OutcomeFailed, FailureClass: FailureLocal, CleanupError: cleanup},
		{Outcome: OutcomeFailed, FailureClass: FailureLocal, Err: cause, CleanupError: cleanup, CleanupClass: FailureClass(255)},
		{Outcome: OutcomeFailed, FailureClass: FailureUsage, CleanupError: cleanup, CleanupClass: FailureLocal},
		{Outcome: OutcomeSuccess, CleanupClass: FailureLocal},
		{Outcome: OutcomeFailed, FailureClass: FailureLocal, Err: cause, CleanupClass: FailureLocal},
	} {
		if settlement.Valid() {
			t.Fatalf("invalid settlement accepted: %+v", settlement)
		}
		current, err := Start(context.Background(), testConfig(func(context.Context, Control) Completion[int] {
			return Completion[int]{Settlement: settlement}
		}))
		if err != nil {
			t.Fatal(err)
		}
		result, err := current.Wait(context.Background())
		if err != nil || !errors.Is(result.Err, ErrInvalidSettlement) || result.Outcome != OutcomeFailed || result.FailureClass != FailureLocal || !result.Settlement.Valid() {
			t.Fatalf("invalid settlement was not surfaced: %+v, %v", result, err)
		}
		if settlement.Err != nil && !errors.Is(result.Err, cause) || result.CleanupError != settlement.CleanupError {
			t.Fatal("invalid settlement lost its original diagnostic or cleanup error")
		}
		if errors.Is(result.Err, cleanup) {
			t.Fatalf("Checked() mixed CleanupError into Err: %+v", result.Settlement)
		}
		if settlement.CleanupError == nil && result.CleanupClass != FailureNone {
			t.Fatalf("Checked() retained non-zero CleanupClass without CleanupError: %+v", result.Settlement)
		}
		if settlement.CleanupError != nil && result.CleanupClass == FailureNone {
			t.Fatalf("Checked() left CleanupClass unset with CleanupError: %+v", result.Settlement)
		}
		for observation := range current.Observations() {
			if lifecycle := observation.Event.(Lifecycle); lifecycle.State == Finished && lifecycle.Settlement != result.Settlement {
				t.Fatal("invalid settlement produced contradictory final views")
			}
		}
	}
}

func TestCompletionHidesFinishedUntilDoneClosesAndRejectsLateStop(t *testing.T) {
	for _, stopBeforeReturn := range []bool{false, true} {
		name := "natural completion"
		wantStateWhileJoining := Running
		wantStopReason := NoStop
		wantLifecycleCount := 2
		if stopBeforeReturn {
			name = "stopped completion"
			wantStateWhileJoining = Stopping
			wantStopReason = ShareStopped
			wantLifecycleCount = 3
		}
		t.Run(name, func(t *testing.T) {
			entered, releaseRun := make(chan struct{}), make(chan struct{})
			joining, releaseCompleted := make(chan struct{}), make(chan struct{})
			config := testConfig(func(_ context.Context, _ Control) Completion[int] {
				close(entered)
				<-releaseRun
				return Completion[int]{Value: 42, Outcome: OutcomeSuccess}
			})
			config.Completed = func(error) {
				close(joining)
				<-releaseCompleted
			}
			current, err := Start(context.Background(), config)
			if err != nil {
				t.Fatal(err)
			}
			<-entered
			if stopBeforeReturn {
				current.Stop(ShareStopped)
			}
			var states []State
			for range wantLifecycleCount - 1 {
				item := <-current.Observations()
				lifecycle, ok := item.Event.(Lifecycle)
				if !ok {
					t.Fatalf("unexpected event before completion: %+v", item)
				}
				states = append(states, lifecycle.State)
			}
			close(releaseRun)
			<-joining

			if got := current.State(); got != wantStateWhileJoining {
				t.Fatalf("state during Completed = %v, want %v", got, wantStateWhileJoining)
			}
			select {
			case <-current.Done():
				t.Fatal("Done closed before Completed returned")
			default:
			}
			select {
			case item, ok := <-current.Observations():
				t.Fatalf("observations emitted or closed during Completed: item=%+v ok=%v", item, ok)
			default:
			}
			// Late stops during Completed must neither alter state/StopReason nor emit Stopping.
			current.Cancel()
			if got := current.State(); got != wantStateWhileJoining {
				t.Fatalf("state after late Cancel during Completed = %v, want %v", got, wantStateWhileJoining)
			}

			changed := current.Changes()
			close(releaseCompleted)
			<-changed
			select {
			case <-current.Done():
			default:
				t.Fatal("Done still open after terminal change notification")
			}
			if got := current.State(); got != Finished {
				t.Fatalf("terminal state = %v, want %v", got, Finished)
			}
			result, err := current.Wait(context.Background())
			if err != nil || result.Value != 42 || result.StopReason != wantStopReason {
				t.Fatalf("result = %+v, err = %v, want stop reason %v", result, err, wantStopReason)
			}
			for item := range current.Observations() {
				if lifecycle, ok := item.Event.(Lifecycle); ok {
					states = append(states, lifecycle.State)
				}
			}
			if len(states) != wantLifecycleCount || states[0] != Running || states[len(states)-1] != Finished {
				t.Fatalf("lifecycle states = %v, want len %d ending in Finished", states, wantLifecycleCount)
			}
			if stopBeforeReturn && states[1] != Stopping {
				t.Fatalf("stopped lifecycle states = %v, want Stopping second", states)
			}
		})
	}
}

func TestOutcomeAndFailureClassStrings(t *testing.T) {
	for _, tc := range []struct {
		outcome Outcome
		want    string
	}{
		{0, ""},
		{OutcomeSuccess, "success"},
		{OutcomePartial, "partial"},
		{OutcomePaused, "paused"},
		{OutcomeCancelled, "cancelled"},
		{OutcomeStopped, "stopped"},
		{OutcomeFailed, "failed"},
		{Outcome(99), ""},
	} {
		if got := tc.outcome.String(); got != tc.want {
			t.Fatalf("Outcome(%d).String() = %q, want %q", tc.outcome, got, tc.want)
		}
	}
	for _, tc := range []struct {
		class FailureClass
		want  string
	}{
		{FailureNone, "none"},
		{FailureLocal, "local"},
		{FailureNetwork, "network"},
		{FailureUsage, "usage"},
		{FailureSourceDrift, "source_drift"},
		{FailureClass(99), ""},
	} {
		if got := tc.class.String(); got != tc.want {
			t.Fatalf("FailureClass(%d).String() = %q, want %q", tc.class, got, tc.want)
		}
	}
}
