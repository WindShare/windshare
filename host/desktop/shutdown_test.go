package desktop

import (
	"context"
	"errors"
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
			if err := a.close(); err != nil {
				t.Fatal(err)
			}
			result, err := current.Wait(context.Background())
			if err != nil || result.StopReason != tc.want {
				t.Fatalf("stop reason = %v, want %v, err = %v", result.StopReason, tc.want, err)
			}
		})
	}
}
func TestReleaseRequiresJoinedEngineEvenWithEnrollmentFailure(t *testing.T) {
	for _, engineErr := range []error{nil, errors.New("local resource still held")} {
		a := newApplication("session", dependencies{
			close: func(context.Context) error { return engineErr },
			log:   func(string, any) {},
		})
		a.beginShutdown()
		a.setup = SetupView{State: "cancel_failed", Error: &Failure{Message: "enrollment failed"}}
		err := a.close()
		if err == nil || ReleasedAfterClose(err) != (engineErr == nil) {
			t.Fatalf("engine = %v, close = %v, released = %v", engineErr, err, ReleasedAfterClose(err))
		}
		if engineErr != nil && !errors.Is(err, engineErr) {
			t.Fatalf("lost engine error: %v", err)
		}
	}
}
