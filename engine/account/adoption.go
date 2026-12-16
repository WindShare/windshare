package account

import (
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine/account/internal/challenge"
)

const (
	denialAccountBlocked    = "account_blocked"
	denialCredentialRevoked = "credential_revoked"
	// A local refinement of account_blocked. The authority consumed the
	// verification but a subsequent lookup found no issued credential.
	denialUnissuedEmail = "blocked_email_registration"
)

// Only an installed device can renew in the background after a refusal.
// With just a setup secret, automatic admission could start a new account.
func (record Record) allowsBackgroundRefresh() bool {
	return record.Denial == "" || record.Credential != nil && record.Denial != denialCredentialRevoked
}

func (record Record) allowsRegistrationEmail() bool {
	return record.Credential == nil && (record.Denial == "" || record.Denial == denialUnissuedEmail)
}

func (record Record) allowsRegistrationLookup() bool {
	return record.Credential == nil && (record.Denial == "" || denialCode(record.Denial) == FailureAccountBlocked)
}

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
		if record.SetupSecret != "" && service.record.sameSetup(record) && service.record.Denial != denialCredentialRevoked {
			service.publishDenialLocked(reason)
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
	service.publishDenialLocked(service.withDenialLocked(service.record).Denial)
}

func (service *Service) publishDenialLocked(reason string) {
	previous := service.record.Denial
	service.record.Denial = reason
	if service.state != StorageError && reason != "" && (previous != reason || service.state != Denied) {
		service.state, service.issue, service.retryAt = Denied, denialFailure(reason), time.Time{}
		service.registrationPermille = 0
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
	if previous.Credential == nil && previous.SetupSecret != "" && service.record.sameSetup(previous) {
		return service.record.Denial
	}
	return ""
}

func (service *Service) withDenialLocked(record Record) Record {
	if record.Denial == denialCredentialRevoked {
		return record
	}
	reason := service.memoryDenialLocked(record, record)
	if reason != "" && (record.Credential != nil || record.Denial == "" || reason == denialCredentialRevoked) {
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

// The snapshot of an earlier command remains independent of these live options.
type accountWorkflow struct {
	profile  profileWorkflow
	login    *pendingLogin
	issuance registrationIssuance
	// The current record carries unsaved verification changes. Keep the
	// durable base only while it can still be reconciled with the shared store.
	verification *retainedVerification
	// A restored file may predate a delivery that was previously saved. Only
	// the last adopted store record can establish what a restart would see.
	publishedDelivery challenge.DeliveryKey
	// The selected record remains the durable baseline for an unsaved rename.
	confirmedUsername string
}

// Both an adopted record and an in-memory verification change can invalidate a
// pending action. Each action follows its own owner, independently of ticket state.
func (service *Service) replaceRecordLocked(record Record) {
	previous := service.record
	service.reconcileLoginLocked(record)
	workflow := &service.workflow
	if !previous.sameRegistrationStep(record) {
		workflow.issuance = registrationIssuance{}
	}
	if !previous.sameDevice(record) {
		workflow.profile = profileWorkflow{}
	} else {
		workflow.profile.reconcile(previous, record)
	}
	if workflow.confirmedUsername != "" && !previous.sameStoredLogin(record) {
		workflow.confirmedUsername = ""
	}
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
	recoveredStorage := service.selection == SelectionUnknown && previousState != ""
	service.selection = SignedOut
	if record.Credential != nil {
		service.selection = Selected
	}
	if record.Denial != "" {
		service.rememberDenialLocked(record, record.Denial)
	}
	record = service.withDenialLocked(record)
	sourceChanged := !service.record.sameSessionSource(record)
	published := verificationOf(record).deliveryKey()
	record, retainedVerification := service.withVerificationLocked(record)
	service.workflow.publishedDelivery = published
	if !retainedVerification {
		service.resolveVerificationLocked(record)
	}
	// A setup can move between work, email and no prompt without a new
	// identity. Saving work during an explicit solve must keep its progress.
	challenge := record.registrationChallenge()
	preserveProgress := service.state == Registering && challenge.Mode == workChallenge
	promptChanged := record.Credential == nil && challenge != service.record.registrationChallenge() && !preserveProgress
	service.replaceRecordLocked(record)
	if sourceChanged || service.state == "" || recoveredStorage || promptChanged {
		// Progress and retry deadlines belong to the previous selection or local store failure.
		service.state, service.issue = service.cachedState(record)
		service.storageErr = nil
		service.registrationPermille, service.retryAt = 0, time.Time{}
	}
	if previousState != "" && previousState != service.state {
		service.emitStateChanged(service.ctx, previousState, service.state, service.issue, time.Time{}, record.Credential)
	}
	if sourceChanged || recoveredStorage {
		if service.config.Diagnostics.Enabled() {
			fields := diagnostics.Fields{
				"state":          diagnostics.Text(string(service.state)),
				"selection":      diagnostics.Text(string(service.selection)),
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
	// Another failed read cannot settle a lost replacement acknowledgement.
	if service.commitUnresolvedLocked() {
		return
	}
	issue := DescribeFailure(err)
	if service.state == StorageError && service.issue == issue {
		service.storageErr = err
		return
	}
	previous := service.state
	service.selection = SelectionUnknown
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
	// Unlike a local reload, a fresh session can confirm a return to the old name.
	service.workflow.confirmedUsername = ""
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
