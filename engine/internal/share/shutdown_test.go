package share

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/engine/internal/task"
)

type failingAcceptOnStop struct {
	*testRelays
	failure error
}

func (r *failingAcceptOnStop) Accept(context.Context) (protocolsession.FrameChannel, error) {
	// The stop path must win the serve select before the failure is observable.
	<-r.stopped
	return nil, r.failure
}

func TestShareStopKeepsLateAcceptFailurePrimary(t *testing.T) {
	accept := errors.New("accept loop failed")
	remote := &relayset.RouteStopError{Cause: errors.New("revocation failed")}
	local := &relayset.ConnectionCloseError{Cause: errors.New("transport close failed")}
	for _, tc := range []struct {
		name    string
		cleanup error
		class   task.FailureClass
	}{
		{"accept alone", nil, task.FailureNone},
		{"remote cleanup", remote, task.FailureNetwork},
		{"mixed cleanup", errors.Join(remote, local), task.FailureLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newShareFixture(t)
			f.relays.cleanupErr = tc.cleanup
			f.dependencies.Relays = func(context.Context, []string, relayset.SenderFactory) (Relays, error) {
				return &failingAcceptOnStop{f.relays, accept}, nil
			}
			ctx, stop := context.WithCancelCause(t.Context())
			done := fixtureRun(f, ctx, Request{})
			if _, err := f.dependencies.Controller.Ready(t.Context()); err != nil {
				t.Fatal(err)
			}
			stop(task.ErrShareStopped)
			got := awaitResult(t, done)
			if !got.Valid() || got.Outcome != task.OutcomeFailed || got.FailureClass != task.FailureNetwork ||
				!errors.Is(got.Err, accept) || errors.Is(got.CleanupError, accept) || got.CleanupClass != tc.class ||
				!errors.Is(got.CleanupError, tc.cleanup) || errors.Is(got.Err, remote) || errors.Is(got.Err, local) {
				t.Fatalf("late accept failure misclassified: %+v", got)
			}
			if tc.cleanup != nil && strings.Count(got.CleanupError.Error(), remote.Error()) != 1 {
				t.Fatalf("relay cleanup reported more than once: %v", got.CleanupError)
			}
		})
	}
}

type delayedCleanupRelays struct {
	*testRelays
	release chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (r *delayedCleanupRelays) Cleanup(ctx context.Context) error {
	r.once.Do(func() { go func() { <-r.release; r.step("cleanup_joined"); close(r.done) }() })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return r.cleanupErr
	}
}

type boundedCleanupFactory struct {
	*testSessionFactory
	relays   *delayedCleanupRelays
	returned chan struct{}
}

func (f *boundedCleanupFactory) Stop(context.Context, string) error {
	f.step("admission_frozen")
	f.relays.StopRecovery()
	expired, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	err := f.relays.Cleanup(expired)
	close(f.returned)
	return err
}

func TestShareJoinsRelayCleanupEvenAfterFactoryTerminalWorkerReturned(t *testing.T) {
	f := newShareFixture(t)
	f.relays.cleanupErr = &relayset.RouteStopError{Cause: errors.New("late revocation failure")}
	relays := &delayedCleanupRelays{testRelays: f.relays, release: make(chan struct{}), done: make(chan struct{})}
	factory := &boundedCleanupFactory{testSessionFactory: f.factory, relays: relays, returned: make(chan struct{})}
	f.prepared.factory = factory
	f.dependencies.Relays = func(context.Context, []string, relayset.SenderFactory) (Relays, error) { return relays, nil }
	ctx, stop := context.WithCancelCause(context.Background())
	done := fixtureRun(f, ctx, Request{})
	if _, err := f.dependencies.Controller.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	stop(task.ErrShareStopped)
	<-factory.returned
	if slices.Contains(f.snapshot(), "source_closed") {
		t.Fatal("factory terminal result released source before relay cleanup join")
	}
	select {
	case <-done:
		t.Fatal("share finished with relay cleanup still alive")
	default:
	}
	close(relays.release)
	result := awaitResult(t, done)
	if result.Outcome != task.OutcomeFailed || result.Err != nil ||
		!errors.Is(result.CleanupError, context.DeadlineExceeded) ||
		!errors.Is(result.CleanupError, f.relays.cleanupErr) ||
		result.FailureClass != task.FailureNetwork || result.CleanupClass != task.FailureNetwork ||
		!result.Settlement.Valid() {
		t.Fatalf("bounded cleanup failure lost or violated orthogonal contract: %+v", result)
	}
	steps := f.snapshot()
	if slices.Index(steps, "cleanup_joined") >= slices.Index(steps, "source_closed") {
		t.Fatalf("source teardown order=%v", steps)
	}
}
