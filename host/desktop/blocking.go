package desktop

import (
	"errors"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayprofile"
)

type RecoveryAction string

const (
	RetryCreation      RecoveryAction = "retry"
	CheckProxySettings RecoveryAction = "check_proxy_settings"
	ConfigureCreation  RecoveryAction = "configure"
	RepairSettings     RecoveryAction = "repair_settings"
	RepairTrustState   RecoveryAction = "repair_trust_state"
	ReplaceBuild       RecoveryAction = "replace_build"
)

type CreationBlockingReason string

const (
	blockingSettingsUnavailable       CreationBlockingReason = "settings_unavailable"
	blockingConfigurationRequired     CreationBlockingReason = "configuration_required"
	blockingFrontendRequired          CreationBlockingReason = "frontend_required"
	blockingSelectedRelaysUnavailable CreationBlockingReason = "selected_relays_unavailable"
)

type CreationBlock struct {
	Reason    CreationBlockingReason `json:"reason"`
	Recovery  RecoveryAction         `json:"recovery"`
	RetryAtMS int64                  `json:"retry_at_ms,omitempty"`
}

func configurationBlocked(reason CreationBlockingReason, err error) operationPhase {
	recovery := ConfigureCreation
	if reason == blockingSettingsUnavailable {
		recovery = RepairSettings
	}
	return awaitingConfiguration{block: CreationBlock{Reason: reason, Recovery: recovery}, failure: failure(string(reason), err)}
}

func (reason CreationBlockingReason) proxyRecovery() (RecoveryAction, bool) {
	switch engine.FailureCode(reason) {
	case engine.FailureProxyConfig:
		// Changing the process environment requires a restart. Fixing the
		// protocol on the proxy itself still allows an explicit retry.
		return CheckProxySettings, true
	case engine.FailureProxyAuth, engine.FailureProxyCertificate, engine.FailureProxyUnavailable:
		return RetryCreation, true
	default:
		return "", false
	}
}

// Only the engine's diagnosis accounts for all independent routes. A proxy
// failure nested in a mixed result cannot explain the entire share.
func proxyWait(failure *Failure) (awaitingNetwork, bool) {
	reason := CreationBlockingReason(failure.EngineCode)
	recovery, ok := reason.proxyRecovery()
	if !ok {
		return awaitingNetwork{}, false
	}
	failure.Code = "network_unavailable"
	return awaitingNetwork{block: CreationBlock{Reason: reason, Recovery: recovery}, failure: failure}, true
}

func admissionFailed(err error) operationPhase {
	failure := engineFailure("creation_failed", err)
	wait, proxy := proxyWait(failure)
	unavailable, _ := errors.AsType[*engine.NetworkUnavailableError](err)
	if !proxy {
		if !errors.Is(err, engine.ErrNetworkUnavailable) {
			return terminal{result: Completion{Outcome: OutcomeFailed, StopReason: NoStopReason, Error: failure.Message}, error: failure}
		}
		failure.Code = "network_unavailable"
		block := directoryBlock(unavailable)
		if block.Recovery != RetryCreation {
			return awaitingConfiguration{block: block, failure: failure}
		}
		wait = awaitingNetwork{block: block, failure: failure}
	}
	if unavailable != nil && !unavailable.RetryAt.IsZero() {
		wait.block.RetryAtMS = unavailable.RetryAt.UnixMilli()
	}
	return wait
}

func directoryBlock(unavailable *engine.NetworkUnavailableError) CreationBlock {
	reason := engine.NetworkDirectoryUnavailable
	if unavailable != nil {
		reason = unavailable.Reason
	}
	if _, proxy := CreationBlockingReason(reason).proxyRecovery(); proxy {
		// A single route reported a proxy issue without agreement from the rest.
		reason = engine.NetworkDirectoryUnavailable
	}
	block := CreationBlock{Reason: CreationBlockingReason(reason), Recovery: RetryCreation}
	switch reason {
	case engine.NetworkUnprovisioned:
		block.Recovery = ConfigureCreation
	case engine.NetworkInvalidConfiguration:
		block.Recovery = ReplaceBuild
	case engine.NetworkTrustStateUnreadable, engine.NetworkTrustStateInvalid, engine.NetworkTrustStateUnwritable:
		block.Recovery = RepairTrustState
	}
	return block
}

func registrationWait(mode relayprofile.IntentMode, err error) (awaitingNetwork, bool) {
	failure := engineFailure(string(blockingSelectedRelaysUnavailable), err)
	if wait, proxy := proxyWait(failure); proxy {
		return wait, true
	}
	// Only a restricted relay set has a user selection to repair when
	// registration failed without a shared proxy diagnosis.
	if mode == relayprofile.Planned {
		return awaitingNetwork{}, false
	}
	return awaitingNetwork{
		block:   CreationBlock{Reason: blockingSelectedRelaysUnavailable, Recovery: RetryCreation},
		failure: failure,
	}, true
}

// A fresh attempt must own a new engine task. Keeping the file and relay
// selections on the operation lets recovery change the relay without reselecting files.
func (a *Application) retainFailedSelectionLocked(op *operation, current running, state engine.ShareSnapshot) bool {
	if a.closing || state.Startup != engine.ShareStartupFailed || state.Authorization != nil || state.Result == nil ||
		state.Result.Outcome != engine.OutcomeFailed || state.Result.FailureClass != engine.FailureNetwork ||
		state.Result.Err == nil {
		return false
	}
	wait, ok := registrationWait(current.relayMode, state.Result.Err)
	if !ok {
		return false
	}
	if op.cancel != nil {
		op.cancel(nil)
		op.cancel = nil
	}
	op.phase = wait
	a.deps.log("host.share_registration_blocked", map[string]string{
		"operation_id":    op.id,
		"task_id":         string(current.task.ID()),
		"blocking_reason": string(wait.block.Reason),
		"recovery":        string(wait.block.Recovery),
		"engine_code":     wait.failure.EngineCode,
	})
	return true
}

func waitingForAdmission(phase operationPhase) bool {
	switch phase.(type) {
	case awaitingConfiguration, awaitingNetwork, awaitingAuthorization:
		return true
	default:
		return false
	}
}

// Relay setup only unblocks configuration, network, and self-hosted approval
// waits. Official authorization waits follow account recovery or explicit switch_relay.
func (op *operation) acceptsSetup(operationID string) bool {
	switch current := op.phase.(type) {
	case awaitingConfiguration:
		return true
	case awaitingNetwork:
		// Editing defaults for a different share does not repair this proxy.
		// Choosing another eligible relay from this share can still help.
		_, proxy := current.block.Reason.proxyRecovery()
		return !proxy || op.id == operationID
	case awaitingAuthorization:
		return current.authority.Kind == engine.ShareSelfHostedAuthorization
	default:
		return false
	}
}
