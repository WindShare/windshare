package account

import (
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

const (
	denialAccountBlocked    = "account_blocked"
	denialCredentialRevoked = "credential_revoked"
)

// A non-login issuance cannot clear a permanent credential revocation or a denial
// recorded after the refresh started, while a retry that began from a reversible
// account block can still restore access after an unblock.
func supersededByDenial(previous, current string) bool {
	return current == denialCredentialRevoked || current != "" && current != previous
}

func deniedIssuance(previous, stored, memory string) (string, bool) {
	if supersededByDenial(previous, stored) {
		return stored, true
	}
	if supersededByDenial(previous, memory) {
		return memory, true
	}
	return "", false
}

// Denials are remembered before persistence. Losing a cache write or loading an
// older record cannot turn an explicit refusal into anonymous admission.
func (service *Service) rememberDenialLocked(record Record, reason string) {
	if record.Credential == nil {
		// A lost issuance reply can leave a denied account identified only by its setup secret.
		if record.SetupSecret != "" && sameIdentity(service.record, record) {
			service.record.Denial = reason
		}
		return
	}
	if service.credentialDenials == nil {
		service.credentialDenials = make(map[[16]byte]string)
	}
	if service.accountDenials == nil {
		service.accountDenials = make(map[[16]byte]string)
	}
	if reason == denialAccountBlocked {
		service.accountDenials[record.Credential.Account] = reason
	} else if service.credentialDenials[record.Credential.ID] != denialCredentialRevoked {
		service.credentialDenials[record.Credential.ID] = reason
	}
	for _, retained := range service.credentials {
		retained.record = service.withDenialLocked(retained.record)
	}
	// An old share can report a denial while the selected account is already
	// in backoff. Only a change to that account may reset its retry deadline.
	previous := service.record.Denial
	service.record = service.withDenialLocked(service.record)
	if service.record.Denial != "" && (previous != service.record.Denial || service.state != Denied) {
		service.state, service.issue, service.retryAt = Denied, denialFailure(service.record.Denial), time.Time{}
	}
	service.notifyLocked()
}

func (service *Service) memoryDenialLocked(previous, issued Record) string {
	if credential := issued.Credential; credential != nil {
		if reason := service.credentialDenials[credential.ID]; reason == denialCredentialRevoked {
			return reason
		}
		if reason := service.accountDenials[credential.Account]; reason != "" {
			return reason
		}
		if reason := service.credentialDenials[credential.ID]; reason != "" {
			return reason
		}
	}
	if previous.Credential == nil && previous.SetupSecret != "" && sameIdentity(service.record, previous) {
		return service.record.Denial
	}
	return ""
}

func (service *Service) withDenialLocked(record Record) Record {
	if record.Denial == denialCredentialRevoked || record.Credential == nil && record.Denial != "" {
		return record
	}
	if reason := service.memoryDenialLocked(record, record); reason != "" {
		record.Denial = reason
	}
	return record
}

func (record Record) registrationChallenge() Challenge {
	if record.Proof == nil {
		return Challenge{}
	}
	return record.Proof.Challenge
}

// Only evidence scoped to the selected setup or device may survive a reload.
// The snapshot of an earlier command remains independent of these live options.
type accountWorkflow struct {
	profile  profileWorkflow
	login    *pendingLogin
	issuance issuanceState
	// The current record carries unsaved verification changes. Keep the
	// durable base only while it can still be reconciled with the shared store.
	verification      *retainedVerification
	passwordConfirmed bool
}

func (service *Service) reconcileWorkflowLocked(record Record, changed bool) Record {
	workflow := &service.workflow
	if changed {
		if workflow.login != nil && record.Credential != nil && record.Credential.ID == workflow.login.issued.Credential {
			service.discardLoginLocked("completed")
		} else {
			service.discardLoginLocked("selection_changed")
		}
		service.releaseVerificationLocked("selection_changed")
		*workflow = accountWorkflow{}
		return record
	}
	if record.Credential != nil && record.Credential.Username != "" {
		workflow.passwordConfirmed = false
	}
	var retained bool
	record, retained = service.withVerificationLocked(record)
	if !retained && workflow.verification != nil {
		service.resolveVerificationLocked(record)
	}
	if record.registrationChallenge() != service.record.registrationChallenge() {
		workflow.issuance = issuanceNone
	}
	return record
}

func (service *Service) replaceRecordLocked(record Record) {
	previous := service.record
	service.workflow.profile.reconcile(previous, record)
	service.record = record
	if before, after := verificationOf(previous).challenge(), verificationOf(record).challenge(); before != after {
		service.scheduleDeliveryExpiryLocked(after)
	}
}

func (service *Service) adoptLocked(record Record) {
	// File reads and retained credential refreshes finish independently. Preserve
	// the issuer barrier even when a slower read selects another local account.
	if !service.currentGenerationLocked(record) {
		record.Certificate, record.Ticket = service.record.Certificate, ""
	}
	record.advanceAccountState(service.record)
	previousState := service.state
	recoveredStorage := service.state == StorageError
	if record.Denial != "" {
		service.rememberDenialLocked(record, record.Denial)
	}
	record = service.withDenialLocked(record)
	selectionChanged := !sameIdentity(service.record, record)
	record = service.reconcileWorkflowLocked(record, selectionChanged)
	// A setup can move between work, email and no prompt without a new
	// identity. Saving work during an explicit solve must keep its progress.
	challenge := record.registrationChallenge()
	preserveProgress := service.state == Registering && challenge.Mode == workChallenge
	promptChanged := record.Credential == nil && challenge != service.record.registrationChallenge() && !preserveProgress
	service.replaceRecordLocked(record)
	if selectionChanged || service.state == "" || recoveredStorage || promptChanged {
		// Progress and retry deadlines belong to the previous selection or local store failure.
		service.state, service.issue = service.cachedState(record)
		service.storageErr = nil
		service.registrationPermille, service.retryAt = 0, time.Time{}
	}
	if previousState != "" && previousState != service.state {
		service.emitStateChanged(service.ctx, previousState, service.state, service.issue, time.Time{}, record.Credential)
	}
	if selectionChanged || recoveredStorage {
		if service.config.Diagnostics.Enabled() {
			fields := diagnostics.Fields{
				"state":          diagnostics.Text(string(service.state)),
				"has_credential": diagnostics.Bool(record.Credential != nil),
			}
			credentialFields(fields, record.Credential)
			service.emitDiagnostic("account_selection_adopted", fields)
		}
		service.wakeRefreshLocked()
	}
	if record.Credential != nil {
		if retained := service.credentials[record.Credential.ID]; retained != nil {
			retained.record = cloneRecord(record)
		}
	}
}

func (service *Service) recordStorageErrorLocked(err error) {
	issue := DescribeFailure(err)
	if service.state == StorageError && service.issue == issue {
		service.storageErr = err
		return
	}
	previous := service.state
	service.state, service.issue, service.storageErr = StorageError, issue, err
	service.registrationPermille, service.retryAt = 0, time.Time{}
	service.notifyLocked()
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{"from": diagnostics.Text(string(previous))}
		issue.AddDiagnosticFields(fields)
		service.emitDiagnostic("account_storage_error", fields)
	}
}

func (service *Service) cachedState(record Record) (State, Failure) {
	switch {
	case record.Denial != "":
		return Denied, denialFailure(record.Denial)
	case record.Credential != nil:
		if service.validTicket(record) {
			return Ready, Failure{}
		}
		return RefreshRequired, Failure{}
	case record.Proof != nil:
		return requiredState(record.Proof.Challenge), Failure{}
	default:
		return Pending, Failure{}
	}
}

// Only a verified, persisted issuance may release a denial. Polling, expiry and
// switching the currently selected account never clear the retained evidence.
func (service *Service) issuedLocked(record Record) {
	service.clearIssuedDenialLocked(record)
	service.adoptLocked(record)
}

func (service *Service) clearIssuedDenialLocked(record Record) {
	if record.Credential != nil {
		delete(service.credentialDenials, record.Credential.ID)
		delete(service.accountDenials, record.Credential.Account)
		if service.record.Credential != nil && service.record.Credential.Account == record.Credential.Account && service.record.Denial == denialAccountBlocked {
			service.record.Denial = ""
		}
		for _, retained := range service.credentials {
			if retained.record.Credential.Account == record.Credential.Account && retained.record.Denial == denialAccountBlocked {
				retained.record.Denial = ""
			}
		}
	}
}
