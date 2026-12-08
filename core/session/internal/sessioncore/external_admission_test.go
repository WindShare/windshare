package sessioncore

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func externalAdmissionRaceIterations() int {
	if testing.Short() {
		return 16
	}
	return 64
}

func TestBeginExternalAdmissionValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runtime *Runtime
		caller  context.Context
		wantErr error
	}{
		{name: "nil runtime", caller: context.Background(), wantErr: session.ErrRuntimeConfig},
		{name: "nil caller", runtime: &Runtime{}, wantErr: session.ErrRuntimeConfig},
		{name: "uninitialized runtime", runtime: &Runtime{}, caller: context.Background(), wantErr: session.ErrRuntimeClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, release, err := tc.runtime.BeginExternalAdmission(tc.caller)
			if !errors.Is(err, tc.wantErr) || ctx != nil || release != nil {
				t.Fatalf("BeginExternalAdmission() = (%v, %v, %v), want (nil, nil, %v)", ctx, release != nil, err, tc.wantErr)
			}
		})
	}
}

func TestBeginCloseCancelsExternalAdmissionsSynchronously(t *testing.T) {
	const (
		admissions = 16
		closers    = 4
	)
	for range externalAdmissionRaceIterations() {
		runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
		runtime.Start()
		caller := context.Background()
		contexts := make([]context.Context, 0, admissions)
		releases := make([]func(), 0, admissions)
		for range admissions {
			ctx, release, err := runtime.BeginExternalAdmission(caller)
			if err != nil {
				t.Fatalf("BeginExternalAdmission failed on open runtime: %v", err)
			}
			contexts = append(contexts, ctx)
			releases = append(releases, release)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range closers {
			wg.Go(func() {
				<-start
				runtime.BeginClose()
				if !errors.Is(runtime.Lifetime().Err(), context.Canceled) {
					t.Errorf("runtime Lifetime still live after BeginClose returned")
					return
				}
				for index, ctx := range contexts {
					if !errors.Is(ctx.Err(), context.Canceled) {
						t.Errorf("external admission %d still live after BeginClose returned", index)
						return
					}
				}
			})
		}
		close(start)
		wg.Wait()

		if caller.Err() != nil {
			t.Fatal("BeginClose canceled caller context")
		}
		if _, _, err := runtime.BeginExternalAdmission(caller); !errors.Is(err, session.ErrRuntimeClosed) {
			t.Fatalf("post-BeginClose admission error = %v, want %v", err, session.ErrRuntimeClosed)
		}
		select {
		case <-runtime.Done():
			t.Fatal("runtime finished before external admissions released")
		default:
		}
		for _, release := range releases {
			release()
		}
		runtime.WaitClosed()
	}
}

func TestBeginExternalAdmissionCloseRace(t *testing.T) {
	const contenders = 8
	for range externalAdmissionRaceIterations() {
		runtime, _ := newUnstartedRuntime(t, protocolsession.RoleSender)
		runtime.Start()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range contenders {
			wg.Go(func() {
				<-start
				ctx, release, err := runtime.BeginExternalAdmission(context.Background())
				if err != nil {
					if !errors.Is(err, session.ErrRuntimeClosed) {
						t.Errorf("racing admission error = %v, want %v", err, session.ErrRuntimeClosed)
					}
					return
				}
				<-ctx.Done()
				if runtime.Lifetime().Err() == nil {
					t.Errorf("external admission canceled before runtime Lifetime")
				}
				release()
			})
		}
		wg.Go(func() {
			<-start
			runtime.Close()
		})
		close(start)
		wg.Wait()
	}
}

func TestCloseExternalAdmissionsCancelsLifetimeBeforeSealing(t *testing.T) {
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleSender)
	t.Cleanup(runtime.AbortBeforeStart)
	ctx, release, err := runtime.BeginExternalAdmission(context.Background())
	if err != nil {
		t.Fatalf("BeginExternalAdmission failed on open runtime: %v", err)
	}
	closed := make(chan struct{})
	go func() {
		runtime.closeExternalAdmissions()
		close(closed)
	}()
	<-ctx.Done()
	if !errors.Is(runtime.Lifetime().Err(), context.Canceled) {
		release()
		<-closed
		t.Fatalf("runtime Lifetime err = %v, want %v when closeExternalAdmissions cancels admission", runtime.Lifetime().Err(), context.Canceled)
	}
	select {
	case <-closed:
		t.Fatal("closeExternalAdmissions returned before admitted work released")
	default:
	}
	release()
	<-closed
}
