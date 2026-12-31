package cli

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/cmd/wind/internal/accountcommand"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/cmd/wind/internal/networkcommand"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/networkdirectory"
	"github.com/windshare/windshare/engine/relayprofile"
)

func (a *App) runShare(ctx context.Context, args []string) int {
	request, parse := a.parseShareRequest(args)
	if parse != requestParseReady {
		return parse.exitCode()
	}
	runtime, err := a.newCommandRuntime(commandShare, request.observation)
	if err != nil {
		if !errors.Is(err, errUserTraceOpen) {
			a.writeCompleteLine("share: command observation could not start")
		}
		return ExitFailure
	}
	defer runtime.Close()
	closeApp, err := a.ensureApplication(runtime.diagnosticSink(), shareNetworkPolicy(request))
	if err != nil {
		runtime.StageCommandFailure(ExitFailure, classifyFailure(err))
		return ExitFailure
	}
	closeEngine := a.observeApplicationClose(closeApp)
	defer func() { _ = closeEngine() }()

	// Ctrl+C means explicitly stop publishing this share. Its cleanup lifetime
	// belongs to the engine and therefore outlives this command's canceled wait.
	current, err := a.application.StartShare(context.WithoutCancel(ctx), a.engineShareRequest(request, runtime))
	if err != nil {
		return runtime.failToStart(err)
	}
	if a.networkSetup != nil {
		networkcommand.ObserveStartup(a.networkSetup, runtime.ObserveNetworkSetup)
	}
	go func() {
		select {
		case <-ctx.Done():
			current.StopShare()
		case <-current.Done():
		}
	}()
	flushObservations, observationsDone := startShareObservationLoop(current.Observations(), runtime)

	ready, readyErr, authRequired := awaitShareStartup(current, runtime.human)
	// Drain pre-publication observations before printing Link: so startup relay
	// lines do not interleave after the published link and ready banner.
	flushObservations()
	var publicationErr error
	if !authRequired && readyErr == nil {
		publicationErr = a.publishEngineShare(ready, request.link, runtime)
		if publicationErr != nil {
			// Service readiness precedes presentation. Even a partial output failure
			// must stop the share and join its work before this command returns.
			current.StopShare()
		} else {
			observeIdleTimeout(current, runtime.human)
		}
	}
	result, waitErr := current.Wait(context.Background())
	// Engine closes Observations() before resolving Done/Wait, so draining finishes promptly.
	<-observationsDone
	runtime.AddDropped(result.Observations.CapacityDropped)
	if waitErr != nil {
		runtime.StageCommandFailure(ExitFailure, classifyFailure(waitErr))
		return ExitFailure
	}
	if authRequired {
		var detail string
		if accounts := a.application.Accounts(); accounts != nil {
			snapshot, _ := accounts.Snapshot()
			switch snapshot.State {
			case account.RegistrationRequired, account.EmailRequired:
				detail = accountcommand.Describe(snapshot)
			case account.RegistrationPaused:
				runtime.StageCommandFailure(ExitNetwork, engine.Failure{Code: engine.FailureAccountRegistrationPaused})
				return ExitNetwork
			case account.StorageError:
				detail = accountcommand.Describe(snapshot) + " Alternatively, " + humanoutput.ConfigureRelaysGuidance + "."
				runtime.StageCommandFailureWithOverride(ExitFailure, engine.Failure{Code: engine.FailureAccountStorageError}, detail)
				return ExitFailure
			}
		}
		runtime.StageCommandFailureWithOverride(ExitNetwork, engine.Failure{Code: engine.FailureRelayAccessDenied}, detail)
		return ExitNetwork
	}
	var startupDetail string
	if !result.Value.Ready && result.Err != nil {
		startupDetail = a.startupAuthorizationDetail(current.Snapshot().Authorization, classifyFailure(result.Err))
	}
	// Close the engine before staging the final command result so shutdown
	// failures align across exit code, trace, and human summary while
	// diagnostics remain open.
	return reportShareResult(runtime, result, publicationErr, closeEngine(), startupDetail)
}

// Attribution may settle after a different route has already published the link.
// Subscribe before reading so an immediate correction cannot be lost.
func observeIdleTimeout(current *engine.ShareTask, renderer *humanoutput.Renderer) {
	var last time.Duration
	for {
		changed := current.Changes()
		if timeout := current.IdleStatus().Timeout; timeout != last {
			renderer.RenderIdleTimeout(timeout)
			last = timeout
		}
		select {
		case <-changed:
		case <-current.Done():
			return
		}
	}
}

func (a *App) startupAuthorizationDetail(authorization *engine.ShareAuthorization, failure engine.Failure) string {
	if authorization == nil || authorization.Kind != engine.ShareOfficialAuthorization {
		return ""
	}
	if failure.Code != engine.FailureRelayAccessDenied && failure.Code != engine.FailureRelayAnonymousDisallowed {
		return ""
	}
	accounts := a.application.Accounts()
	if accounts == nil {
		return ""
	}
	snapshot, _ := accounts.Snapshot()
	if snapshot.State == account.Denied {
		// The share renderer already sanitizes operator-defined policy reasons.
		if snapshot.PolicyReason != "" {
			return "Official-service access denied: " + snapshot.PolicyReason
		}
		return accountcommand.Describe(snapshot)
	}
	if failure.Code != engine.FailureRelayAnonymousDisallowed {
		return ""
	}
	switch snapshot.State {
	case account.RegistrationRequired, account.EmailRequired, account.RegistrationPaused:
		return accountcommand.Describe(snapshot)
	default:
		if snapshot.Account != "" {
			return "Could not verify your official account, and these official relays require a signed-in account. Run wind account refresh or retry once account access is ready."
		}
		return ""
	}
}

func startShareObservationLoop(observations <-chan engine.Observation, runtime *commandRuntime) (func(), <-chan struct{}) {
	flush := make(chan chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case value, ok := <-observations:
				if !ok {
					return
				}
				runtime.ObserveEngine(value)
			case ack := <-flush:
				if !drainQueuedObservations(observations, runtime) {
					close(ack)
					return
				}
				close(ack)
			}
		}
	}()
	return func() {
		ack := make(chan struct{})
		select {
		case flush <- ack:
			<-ack
		case <-done:
		}
	}, done
}

func drainQueuedObservations(observations <-chan engine.Observation, runtime *commandRuntime) bool {
	for {
		select {
		case value, ok := <-observations:
			if !ok {
				return false
			}
			runtime.ObserveEngine(value)
		default:
			return true
		}
	}
}

// The foreground command must yield the terminal for account setup only
// when the share can no longer publish without user intervention.
func awaitShareStartup(current *engine.ShareTask, renderer *humanoutput.Renderer) (engine.ShareReady, error, bool) {
	var announced time.Time
	var loginOffered bool
	for {
		changed := current.Changes()
		snapshot := current.Snapshot()
		switch snapshot.Startup {
		case engine.SharePreparing, engine.ShareAuthorizationOptional:
			if at := snapshot.StartupRetryAt; !at.IsZero() && snapshot.State == engine.TaskRunning {
				if !at.Equal(announced) {
					renderer.RenderStartupRetry(at)
					announced = at
				}
				// A pending proof alone should never interrupt a successful
				// anonymous startup with account instructions.
				if snapshot.Startup == engine.ShareAuthorizationOptional && !loginOffered {
					renderer.RenderOptionalLogin()
					loginOffered = true
				}
			}
		case engine.ShareReadyReached:
			return snapshot.Ready, nil, false
		case engine.ShareStartupFailed:
			return engine.ShareReady{}, snapshot.StartupError, false
		case engine.ShareAuthorizationRequired:
			if snapshot.State == engine.TaskRunning && current.CancelBeforeReady() {
				return engine.ShareReady{}, nil, true
			}
			// Preserve a concurrent publication, failure or explicit stop.
			ready, err := current.Ready(context.Background())
			return ready, err, false
		}
		select {
		case <-changed:
		case <-current.Done():
		}
	}
}

func (a *App) engineShareRequest(request shareRequest, runtime *commandRuntime) engine.ShareRequest {
	return engine.ShareRequest{
		IdlePolicy:  request.idlePolicy,
		Source:      filesystem.ShareSource(request.paths),
		RelayIntent: request.relayIntent, TURNServices: request.turnServices,
		Frontend:    request.link.frontURL,
		ChunkSize:   request.chunkSize,
		Diagnostics: runtime.diagnosticSink(),
	}
}

func (a *App) publishEngineShare(ready engine.ShareReady, presentation shareLinkPresentation, runtime *commandRuntime) error {
	if ready.Frontend != "" {
		presentation.frontURL = ready.Frontend
	}
	payload, err := buildShareCapabilityPayload(ready.Capability, presentation)
	if err != nil {
		return errors.Join(errShareCapabilityEncoding, err)
	}
	defer clear(payload)
	if err := publishShareCapability(a.Stdout, payload); err != nil {
		return errors.Join(errShareCapabilityOutput, err)
	}
	runtime.PublishShareReady(ready.SelectedRootSummary, ready.RelayOrigin)
	return nil
}

func reportShareResult(runtime *commandRuntime, result engine.TaskResult[engine.ShareResult], publicationErr, closeErr error, startupDetail string) int {
	if publicationErr != nil {
		// The engine settles service shutdown separately. Its stop outcome and
		// cleanup failures cannot turn an output error into success or usage error.
		exit := ExitFailure
		var primary engine.Failure
		switch {
		case errors.Is(publicationErr, errShareCapabilityEncoding):
			exit = ExitUsage
			primary = engine.Failure{Code: engine.FailureCapabilityInvalid}
		case errors.Is(publicationErr, errShareCapabilityOutput):
			primary = engine.Failure{Code: engine.FailurePublication}
		default:
			primary = classifyFailure(publicationErr)
		}
		runtime.stageCommandFailure(exit, primary, "", secondaryCleanupFailure(publicationErr, result.CleanupError), engine.ReceiveCleanupNone)
		return exit
	}
	code := exitCodeForClass(result.FailureClass)
	cause := result.PrimaryOrCleanupError()
	if code == ExitOK && closeErr != nil {
		code = ExitFailure
		cause = closeErr
	}
	cleanupFailure := secondaryCleanupFailure(result.Err, result.CleanupError)
	if !result.Value.Ready && cause != nil {
		if code != ExitOK {
			runtime.stageCommandFailure(code, classifyFailure(cause), startupDetail, cleanupFailure, engine.ReceiveCleanupNone)
		}
		return code
	}
	stoppedCleanly := code == ExitOK
	var failure *engine.Failure
	if !stoppedCleanly {
		f := classifyFailure(cause)
		failure = &f
	} else {
		cleanupFailure = nil
	}
	runtime.StageShareResult(code, humanoutput.ShareResult{
		Published:      result.Value.Ready,
		StoppedCleanly: stoppedCleanly,
		StopReason:     result.StopReason,
		Elapsed:        result.Value.Elapsed,
		Failure:        failure,
		CleanupFailure: cleanupFailure,
	})
	return code
}

// shareNetworkPolicy declares command-scoped network policy overrides for
// wind share. Explicit or saved --front-url overrides skip built-in frontend
// HEAD probes while keeping LinkHost and BackupEntry intact for alias
// eligibility. Planned shares keep periodic directory refresh and follow the
// saved community preference; configured-only and explicit --relay shares
// disable the community subsystem and refresh the signed directory only when
// local trust expires so startup stays quiet while ICE keeps signed STUN
// endpoints over time.
func shareNetworkPolicy(request shareRequest) networkPolicy {
	policy := networkPolicy{
		skipFrontendProbes: request.link.frontURL != "",
	}
	if request.relayIntent.Mode() == relayprofile.Planned {
		policy.disableCommunity = !request.relayIntent.CommunityAllowed()
		return policy
	}
	policy.directoryRefresh = networkdirectory.RefreshWhenExpired
	policy.disableCommunity = true
	return policy
}
