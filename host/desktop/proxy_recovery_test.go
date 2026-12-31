package desktop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

func TestProxyConfigurationPreservesAdmissionIntent(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode relayprofile.IntentMode
	}{
		{"automatic", relayprofile.Planned},
		{"configured only", relayprofile.ConfiguredOnly},
		{"explicit", relayprofile.Explicit},
	} {
		for _, stage := range []string{"planning", "registration"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				a, task, _ := fixture(t)
				settings := configured()
				settings.ConfiguredOnly = tc.mode == relayprofile.ConfiguredOnly
				a.deps.load = func() (relayconfig.Config, error) { return settings, nil }
				create := createRequest()
				relays := settings.ActiveRelays
				if tc.mode == relayprofile.Explicit {
					create.Relays = []string{"https://chosen.example"}
					relays = create.Relays
				}
				want := CreationBlock{Reason: "proxy_config", Recovery: CheckProxySettings}
				if stage == "planning" {
					deadline := time.Unix(1_800_000_000, 0)
					want.RetryAtMS = deadline.UnixMilli()
					a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
						return nil, &engine.NetworkUnavailableError{Reason: engine.NetworkProxyConfig, RetryAt: deadline}
					}
				} else {
					cause := &proxyroute.Failure{Problem: proxyroute.Configuration}
					failRegistration(task, errors.Join(cause, cause))
				}
				checkRelayRetry(t, a, create, tc.mode, relays, want)
			})
		}
	}
}

func failRegistration(task *fakeShare, cause error) {
	task.finish()
	task.state.Startup = engine.ShareStartupFailed
	task.state.StartupError = cause
	task.state.Result = &engine.TaskResult[engine.ShareResult]{
		Outcome: engine.OutcomeFailed, FailureClass: engine.FailureNetwork, Err: cause,
	}
}

func TestAutomaticRegistrationOnlyRetainsSharedProxyFailures(t *testing.T) {
	config := &proxyroute.Failure{Problem: proxyroute.Configuration}
	auth := &proxyroute.Failure{Problem: proxyroute.Authentication}
	offline := errors.New("relay offline")
	for _, tc := range []struct {
		name   string
		cause  error
		reason CreationBlockingReason
	}{
		{"proxy authentication", auth, "proxy_auth"},
		{"proxy certificate", &proxyroute.Failure{Problem: proxyroute.Certificate}, "proxy_certificate"},
		{"proxy offline", &proxyroute.Failure{Problem: proxyroute.Connection}, "proxy_unavailable"},
		{"relay offline", offline, ""},
		{"independent outage", errors.Join(config, offline), ""},
		{"different proxy problems", errors.Join(config, auth), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, task, _ := fixture(t)
			failRegistration(task, tc.cause)
			a.execute(createRequest())
			a.work.Wait()
			view := a.snapshot().Shares[0]
			if tc.reason == "" {
				if view.State != Finished || view.Blocking != nil {
					t.Fatalf("unrelated failure retained: %+v", view)
				}
			} else if view.State != AwaitingNetwork || view.Blocking == nil || view.Blocking.Reason != tc.reason || view.Blocking.Recovery != RetryCreation {
				t.Fatalf("state=%s block=%+v", view.State, view.Blocking)
			}
		})
	}
}

func TestProxyDiagnosisRequiresAgreementBeforeTaskCreation(t *testing.T) {
	route := &engine.NetworkUnavailableError{Reason: engine.NetworkProxyConfig}
	mixed := errors.Join(route, errors.New("independent relay unavailable"))
	wait, ok := admissionFailed(mixed).(awaitingNetwork)
	if !ok || wait.block.Reason != CreationBlockingReason(engine.NetworkDirectoryUnavailable) || wait.block.Recovery != RetryCreation {
		t.Fatalf("mixed failure blamed a single proxy: %+v", wait.block)
	}
}

func TestProxyFailureAfterPublicationCannotReopenAdmission(t *testing.T) {
	a, task, _ := fixture(t)
	task.ready()
	task.finish()
	task.state.Result = &engine.TaskResult[engine.ShareResult]{
		Outcome: engine.OutcomeFailed, FailureClass: engine.FailureNetwork,
		Err: &proxyroute.Failure{Problem: proxyroute.Configuration},
	}
	a.execute(createRequest())
	a.work.Wait()
	view := a.snapshot().Shares[0]
	if view.State != Finished || view.Blocking != nil || view.Result == nil || view.Result.Outcome != OutcomeFailed {
		t.Fatalf("published share returned to admission: %+v", view)
	}
}

func TestProxyRecoveryOnlyResumesFromOwnSetup(t *testing.T) {
	a, task, starts := fixture(t)
	a.deps.start = func(context.Context, engine.ShareRequest) (shareTask, error) {
		if starts.Add(1) == 1 {
			return nil, &engine.NetworkUnavailableError{Reason: engine.NetworkProxyConfig}
		}
		return task, nil
	}
	a.deps.setup = func(_ context.Context, input SetupInput, _ func(relaysetup.Progress)) (SetupResult, error) {
		return SetupResult{RelaySaved: true, RelayURL: input.RelayURL}, nil
	}
	a.execute(createRequest())
	a.work.Wait()
	global := setupRequest()
	global.OperationID = ""
	global.Setup.ID = "defaults"
	if reply := a.execute(global); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	a.work.Wait()
	if starts.Load() != 1 || a.snapshot().Shares[0].State != AwaitingNetwork {
		t.Fatal("unrelated settings retried the blocked share")
	}
	if reply := a.execute(setupRequest()); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	a.work.Wait()
	if starts.Load() != 2 || a.snapshot().Shares[0].TaskID != string(task.ID()) {
		t.Fatal("share-specific setup did not resume the selection")
	}
}
