package desktop

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine"
)

func TestShutdownDuringShareStartPreservesFirstStopReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		want engine.StopReason
	}{
		{"shutdown", engine.ApplicationClosed},
		{"cancel before shutdown", engine.Cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := fixture(t)
			app, err := engine.New(engine.Config{Share: engine.ShareDependencies{
				Prepare: func(ctx context.Context, _ liveshare.SenderConfig) (engine.PreparedShare, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			a.deps.close = app.Close
			started := make(chan *engine.ShareTask, 1)
			release := make(chan struct{})
			a.deps.start = func(ctx context.Context, req engine.ShareRequest) (shareTask, error) {
				current, err := app.StartShare(ctx, req)
				if err != nil {
					t.Error(err)
					started <- nil
					return nil, err
				}
				started <- current
				<-release
				return current, nil
			}
			a.execute(createRequest())
			current := <-started
			if current == nil {
				t.FailNow()
			}
			if tc.want == engine.Cancelled {
				a.execute(Request{Command: "cancel", OperationID: "operation"})
			}
			// Only parent cancellation can reach the engine before start returns.
			a.beginShutdown()
			select {
			case <-current.Done():
			case <-time.After(time.Second):
				t.Error("task did not stop before admission returned")
			}
			close(release)
			if err := a.close().Err; err != nil {
				t.Fatal(err)
			}
			result, err := current.Wait(context.Background())
			if err != nil || result.StopReason != tc.want {
				t.Fatalf("stop reason = %v, want %v, err = %v", result.StopReason, tc.want, err)
			}
		})
	}
}

func TestAdmissionWithoutTaskPreservesFirstStopReason(t *testing.T) {
	for _, first := range []StopReason{Cancelled, ApplicationClosed} {
		t.Run(string(first), func(t *testing.T) {
			a, _, _ := fixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
				close(entered)
				<-release
				return nil, engine.ErrNetworkUnavailable
			}
			a.execute(createRequest())
			<-entered
			cancel := Request{Command: "cancel", OperationID: "operation"}
			if first == Cancelled {
				a.execute(cancel)
				a.beginShutdown()
			} else {
				a.beginShutdown()
				a.execute(cancel)
			}
			close(release)
			a.work.Wait()
			share := a.snapshot().Shares[0]
			if share.Result == nil || share.Result.Outcome != OutcomeCancelled || share.Result.StopReason != first {
				t.Fatalf("late admission = %+v, want cancellation by %s", share, first)
			}
		})
	}
}

func TestCloseSeparatesEngineReleaseFromEnrollmentCleanup(t *testing.T) {
	engineErr := errors.New("local resource still held")
	const enrollmentFailure = "enrollment cancellation failed"
	for _, tc := range []struct {
		name             string
		engineErr        error
		enrollmentFailed bool
		wantReleased     bool
	}{
		{"clean", nil, false, true},
		{"enrollment only", nil, true, true},
		{"engine only", engineErr, false, false},
		{"both", engineErr, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApplication("session", dependencies{
				close: func(context.Context) error { return tc.engineErr },
				log:   func(string, any) {},
			})
			a.beginShutdown()
			if tc.enrollmentFailed {
				a.setup = SetupView{State: "cancel_failed", Error: &Failure{Message: enrollmentFailure}}
			}
			result := a.close()
			if result.Released != tc.wantReleased {
				t.Fatalf("close = %+v, want released %v", result, tc.wantReleased)
			}
			if tc.engineErr == nil && !tc.enrollmentFailed && result.Err != nil {
				t.Fatalf("clean close returned %v", result.Err)
			}
			if errors.Is(result.Err, engineErr) != (tc.engineErr != nil) {
				t.Fatalf("engine error mismatch: %v", result.Err)
			}
			if strings.Contains(errorText(result.Err), enrollmentFailure) != tc.enrollmentFailed {
				t.Fatalf("enrollment error mismatch: %v", result.Err)
			}
		})
	}
}
