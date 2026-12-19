package account

// RecoveryAction is advice for one receipt or one current state. It never
// authorizes a retry, a change of account, or a different share attribution.
type RecoveryAction string

const (
	SignInAgain         RecoveryAction = "sign_in_again"
	UseNewPassword      RecoveryAction = "use_new_password"
	SignInIfConfigured  RecoveryAction = "sign_in_if_configured"
	CheckAccount        RecoveryAction = "check_account"
	CheckChange         RecoveryAction = "check_change"
	CheckDevice         RecoveryAction = "check_device"
	RetryRevocation     RecoveryAction = "retry_revocation"
	CheckDelivery       RecoveryAction = "check_delivery"
	EnterEmailCode      RecoveryAction = "enter_email_code"
	UseSessionCode      RecoveryAction = "use_session_code"
	RequestEmailCode    RecoveryAction = "request_email_code"
	CheckRegistration   RecoveryAction = "check_registration"
	RestartRegistration RecoveryAction = "restart_registration"
	ResumeRegistration  RecoveryAction = "resume_registration"
	RetryLater          RecoveryAction = "retry_later"
	WaitForRetry        RecoveryAction = "wait_for_retry"
)

func (s Snapshot) emailRecovery() RecoveryAction {
	if s.EmailCodePending {
		return EnterEmailCode
	}
	return RequestEmailCode
}

func (issuance issuanceState) lookup() RecoveryAction {
	switch issuance {
	case issuanceNeedsCheck:
		return CheckRegistration
	case issuanceAwaitingSave:
		return ResumeRegistration
	default:
		return ""
	}
}

func (s Snapshot) recovery(issuance issuanceState, denial string) RecoveryAction {
	lookup := issuance.lookup()
	// A blocked registration still needs a way to save a confirmed issuance.
	// Without a local credential, only a ticket lookup can distinguish an
	// issued device from a mailbox that needs fresh verification.
	if s.State == Denied && s.Failure.Code == FailureAccountBlocked {
		switch {
		case s.Selection == Selected:
			return CheckDevice
		case lookup != "":
			return lookup
		case denial == denialUnissuedEmail:
			return s.emailRecovery()
		default:
			return CheckRegistration
		}
	}
	// While setup is unresolved, the same stored proof would otherwise
	// offer a second verification.
	if lookup != "" && s.Selection == SignedOut {
		switch s.State {
		case EmailRequired, RegistrationRequired, Pending:
			return lookup
		case Unavailable:
			if s.Failure.Code != FailureRateLimited || !s.Active || s.RetryAt.IsZero() {
				return lookup
			}
		}
	}
	switch s.State {
	case EmailRequired:
		return s.emailRecovery()
	case Unavailable:
		if s.Active && !s.RetryAt.IsZero() {
			return WaitForRetry
		}
	case RegistrationPaused, Denied, StorageError:
	default:
		return ""
	}
	return s.failureRecovery(s.Failure)
}

// The command already owns its input. Even a coalesced first observation
// must check that its advice is still applicable.
func ResolveCommandFailure(err error, current Snapshot) CommandFailure {
	receipt := describeCommandFailure(err)
	return receipt.resolve(current)
}

func (receipt CommandFailure) resolve(current Snapshot) CommandFailure {
	// An unreadable selection hides even a delivery retained in memory.
	// It cannot establish that the code expired or that a resend is needed.
	if current.Selection == SelectionUnknown && (receipt.Storage.Kind == StorageCommitUnknown || receipt.deliveryWrite.HasDelivery()) {
		receipt.Recovery = CheckAccount
		return receipt
	}
	if receipt.proposedDevice.account != "" && current.selectionKey() == receipt.proposedDevice {
		receipt.owner = commandOwner{scope: deviceOwner, device: receipt.proposedDevice}
	} else if current.Selection != SelectionUnknown && !receipt.owner.matches(current) {
		return receipt.retire(current)
	}
	if receipt.Storage.Kind == StorageCommitUnknown {
		receipt = receipt.settleWrite(current)
	}
	// A check can establish an access problem without resolving the change.
	// Report the obstacle to checking it while keeping the original attempt.
	if !receipt.SelectionChanged && receipt.Attempt.Outcome == Unconfirmed &&
		(current.State == Denied || current.State == StorageError) {
		switch receipt.Attempt.Operation {
		case CommandNickname, CommandConfirmProfileEmail, CommandRevokeCurrent:
			receipt.Failure = current.Failure
			receipt.Recovery = current.Recovery
			return receipt
		case CommandRegister, CommandVerify:
			// A previously blocked mailbox can also encounter an unrelated
			// network failure while submitting a new code.
			if receipt.Code == current.Failure.Code {
				receipt.Recovery = current.Recovery
				return receipt
			}
		}
	}
	switch {
	case receipt.SelectionChanged:
		receipt.Recovery = CheckAccount
	case receipt.deliveryWrite.HasDelivery():
		return receipt.reconcileVerification(current)
	default:
		receipt.Recovery = commandRecovery(receipt, current)
	}
	return receipt.reconcileAdvice(current)
}

// A delayed read establishes what is visible, never that the directory sync
// succeeded. The device or delivery must match the proposed write exactly.
func (receipt CommandFailure) settleWrite(current Snapshot) CommandFailure {
	switch {
	case receipt.proposedDevice.account != "" && current.selectionKey() == receipt.proposedDevice,
		current.deliverySource == storedDelivery && receipt.deliveryWrite == current.delivery:
		receipt.Storage.Kind = StorageDurabilityUncertain
	default:
		// An edit to the same device cannot be proved by its identity alone.
		receipt.Storage.Kind = StorageWriteFailed
	}
	receipt.proposedDevice = selectionKey{}
	receipt.Effect = receipt.Attempt.effect(receipt.Failure)
	return receipt
}

// A different setup can retire an operation without anyone signing in.
// Never present its code or account lookup as a way to finish the old setup.
func (receipt CommandFailure) retire(current Snapshot) CommandFailure {
	changedSetup := receipt.owner.scope == registrationOwner && current.Selection == SignedOut
	if receipt.Storage.Kind == StorageCommitUnknown {
		receipt.Storage = StorageFailure{}
		receipt.proposedDevice = selectionKey{}
		if receipt.Code == FailureStorage {
			receipt.Code = FailureAccountChanged
		}
	}
	receipt.SelectionChanged = !changedSetup
	receipt.Recovery = CheckAccount
	if changedSetup {
		if receipt.Code == FailureAccountChanged {
			receipt.Code = FailureSetupChanged
		}
		return receipt.withdraw()
	}
	return receipt
}

func commandRecovery(receipt CommandFailure, current Snapshot) RecoveryAction {
	op := receipt.Attempt.Operation
	switch receipt.Attempt.Outcome {
	case Unconfirmed:
		switch op {
		case CommandPassword:
			return UseNewPassword
		case CommandVerify, CommandResume, CommandRegister:
			return CheckRegistration
		case CommandRevokeCurrent:
			return CheckDevice
		case CommandRevoke:
			return RetryRevocation
		case CommandNickname, CommandConfirmProfileEmail:
			return CheckChange
		case CommandRequestProfileEmail, CommandEmail:
			return CheckDelivery
		case CommandLogin:
			return RetryLater
		}
	case Confirmed:
		if receipt.Effect == AwaitingSave && (op == CommandVerify || op == CommandRegister || op == CommandResume) {
			return ResumeRegistration
		}
		if receipt.Effect == LoginNotSaved {
			if current.Selection == SelectionUnknown {
				return CheckAccount
			}
			return SignInAgain
		}
		// A password change keeps the current device credential. A failed
		// write alone calls for storage repair, not another login.
		if op == CommandPassword && (receipt.Code == FailureCredentialRevoked || receipt.Code == FailureInvalidDeviceCredential) {
			return UseNewPassword
		}
		return ""
	}
	return current.recoveryForFailure(receipt)
}

// When the outcome alone gives no guidance, the latest delivery or scheduled
// retry can change which recovery action is still available.
func (current Snapshot) recoveryForFailure(receipt CommandFailure) RecoveryAction {
	op := receipt.Attempt.Operation
	if receipt.Code == FailureAccountBlocked {
		// Login authenticates its target, which need not be the active account.
		if op == CommandLogin || current.Failure.Code != FailureAccountBlocked {
			return ""
		}
		return current.Recovery
	}
	if op == CommandEmail && receipt.Code == FailureEmailRegistrationDisabled {
		if current.State == EmailRequired || current.State == Denied {
			return current.Recovery
		}
		return RestartRegistration
	}
	if receipt.Code == FailureSetupChanged && (current.State == EmailRequired || current.State == Denied) {
		// Another process may already have delivered the code we need.
		return current.Recovery
	}
	if op == CommandResume && (receipt.Code == FailureUnreachable || receipt.Code == FailureTimeout) {
		return CheckRegistration
	}
	if op == CommandRequestProfileEmail && receipt.Code == FailureSetupChanged {
		return current.deliveryAdvice(op)
	}
	if op == CommandConfirmProfileEmail && receipt.Code == FailureSetupChanged {
		if current.PendingEmail.Challenge.ID == "" {
			return CheckAccount
		}
		return EnterEmailCode
	}
	if op == CommandRefresh && current.Recovery == WaitForRetry && current.Failure.sameCause(receipt.Failure) {
		return WaitForRetry
	}
	return current.failureRecovery(receipt.Failure)
}

// Two refreshes can hit the same limit a second apart. The wait changes
// the displayed time, but it does not create a second recovery action.
func (issue Failure) sameCause(other Failure) bool {
	issue.RetryAfterSeconds, other.RetryAfterSeconds = 0, 0
	return issue == other
}

func (s Snapshot) failureRecovery(issue Failure) RecoveryAction {
	switch issue.Code {
	case FailureInvalidDeviceCredential, FailureCredentialRevoked, FailureUnknownAccount:
		if s.Username != "" {
			return SignInAgain
		}
		// The password may have been set on another device or in a previous process.
		return SignInIfConfigured
	case FailureAlreadyRegistered, FailureCredentialOwner, FailureAccountChanged:
		return CheckAccount
	case FailureEmailCodeIncorrect:
		return EnterEmailCode
	case FailureEmailRequired, FailureEmailCodeRejected:
		return RequestEmailCode
	case FailureSetupChanged, FailureSetupExpired:
		return RestartRegistration
	case FailureRateLimited, FailureTimeout, FailureOperation, FailureRegistrationUnavailable:
		return RetryLater
	case FailureServiceResponse:
		if issue.ResponseIssue != ResponseExpired {
			return RetryLater
		}
	}
	return ""
}

func (s Snapshot) reviewPending(op Operation) bool {
	return op == CommandNickname && s.ProfileReview.Nickname ||
		op == CommandConfirmProfileEmail && s.ProfileReview.Email
}

func (s Snapshot) deliveryID(op Operation) string {
	switch op {
	case CommandRequestProfileEmail, CommandConfirmProfileEmail:
		return s.PendingEmail.Challenge.ID
	default:
		return s.registrationCodeID
	}
}

// A replaced workflow is terminal. Returning to a previously selected account
// must not resurrect buttons for an operation that has already been retired.
func (receipt CommandFailure) FollowUp(current Snapshot) CommandFailure {
	if receipt.SelectionChanged || receipt.Feedback == FeedbackRetired {
		return receipt
	}
	// An unreadable selection can temporarily prevent a new login or hide a
	// delivery. Recheck ownership before restoring either action.
	if receipt.Effect == LoginNotSaved || receipt.Storage.Kind == StorageCommitUnknown ||
		receipt.deliveryWrite.HasDelivery() && receipt.Recovery != "" {
		return receipt.resolve(current)
	}
	if current.Selection == SelectionUnknown {
		return receipt
	}
	if !receipt.owner.matches(current) {
		return receipt.retire(current)
	}
	return receipt.reconcileAdvice(current)
}

// Withdrawal is part of the receipt so a reconnect or a coalesced update
// cannot turn a superseded error into feedback on a fresh form.
func (receipt CommandFailure) withdraw() CommandFailure {
	receipt.Recovery = ""
	if receipt.Attempt.Outcome != Confirmed && receipt.Storage.Kind == "" {
		receipt.Feedback = FeedbackRetired
	}
	return receipt
}

func (receipt CommandFailure) reconcileAdvice(current Snapshot) CommandFailure {
	if current.Selection == SelectionUnknown {
		return receipt
	}
	op := receipt.Attempt.Operation
	// A paused registration may be reported by admission, verification or
	// delivery. All three answers refer to the same original delivery.
	if receipt.Code == FailureRegistrationUnavailable {
		return receipt.refusedDelivery(current, RetryLater)
	}
	if op == CommandEmail || op == CommandRequestProfileEmail {
		switch receipt.Code {
		case FailureEmailDeliveryUnavailable:
			return receipt.refusedDelivery(current, RetryLater)
		case FailureEmailRecipientRejected, FailureEmailDeliveryTimeout:
			return receipt.refusedDelivery(current, RequestEmailCode)
		}
	}
	switch receipt.Recovery {
	case EnterEmailCode, UseSessionCode, RequestEmailCode, CheckDelivery, CheckRegistration, ResumeRegistration:
		return receipt.reconcileVerification(current)
	case CheckChange:
		if !current.reviewPending(op) || op == CommandConfirmProfileEmail && receipt.deliveryReplaced(current) {
			if current.State != Denied && current.State != StorageError {
				return receipt.withdraw()
			}
			// A shared renewal can finish after the original outcome check.
			// Explain why the unresolved edit can no longer be checked.
			receipt.Failure = current.Failure
			receipt.Recovery = current.Recovery
		}
	case WaitForRetry:
		if current.Recovery != WaitForRetry || !current.Failure.sameCause(receipt.Failure) {
			return receipt.withdraw()
		}
	}
	return receipt
}

// A refusal rules out this send only. A prior send whose reply was lost
// may have replaced the saved code. Only verification can settle that.
func (receipt CommandFailure) refusedDelivery(current Snapshot, withoutCode RecoveryAction) CommandFailure {
	op := receipt.Attempt.Operation
	if receipt.deliveryReplaced(current) {
		return receipt.withdraw()
	}
	if receipt.Code == FailureRegistrationUnavailable {
		// A successful policy check can reopen delivery without issuing a code
		// or advancing the revision. The pause no longer explains that prompt.
		if current.State == RegistrationPaused {
			receipt.Recovery = RetryLater
			return receipt
		}
		if !current.EmailCodePending {
			return receipt.withdraw()
		}
	}
	if !current.acceptsEmailAdvice(op) {
		return receipt.withdraw()
	}
	receipt.Recovery = current.deliveryAdvice(op)
	if receipt.Recovery == RequestEmailCode {
		receipt.Recovery = withoutCode
	}
	return receipt
}

func (receipt CommandFailure) deliveryReplaced(current Snapshot) bool {
	original := receipt.owner.delivery
	if receipt.deliveryWrite.HasDelivery() {
		original = receipt.deliveryWrite
	}
	active := current.deliveryID(receipt.Attempt.Operation)
	return current.delivery.Revision != original.Revision || active != "" && current.delivery != original
}

func (s Snapshot) deliveryAdvice(op Operation) RecoveryAction {
	if s.deliveryID(op) == "" {
		return RequestEmailCode
	}
	if s.deliverySource == sessionDelivery {
		return UseSessionCode
	}
	return EnterEmailCode
}

func (receipt CommandFailure) reconcileVerification(current Snapshot) CommandFailure {
	op := receipt.Attempt.Operation
	if receipt.deliveryReplaced(current) {
		// An explicit stale-form refusal directs the user to the latest mail.
		// A mistyped answer or a lost reply says nothing about the new code.
		if receipt.redirectsToLatestCode(current) {
			receipt.Recovery = current.deliveryAdvice(op)
			return receipt
		}
		return receipt.withdraw()
	}
	if receipt.Recovery == CheckRegistration || receipt.Recovery == ResumeRegistration {
		// An issuance can outlive the code. A manual lookup after restart
		// may also be the only evidence that a check is needed.
		if current.Recovery == CheckRegistration || current.Recovery == ResumeRegistration {
			receipt.Recovery = current.Recovery
		} else if op != CommandResume || receipt.Recovery != CheckRegistration {
			return receipt.withdraw()
		}
		return receipt
	}
	if !current.acceptsEmailAdvice(op) {
		return receipt.withdraw()
	}
	if receipt.deliveryWrite.HasDelivery() || receipt.Recovery == EnterEmailCode || receipt.Recovery == UseSessionCode {
		receipt.Recovery = current.deliveryAdvice(op)
	}
	return receipt
}

func (s Snapshot) acceptsEmailAdvice(op Operation) bool {
	if op == CommandRequestProfileEmail || op == CommandConfirmProfileEmail {
		return s.State != Denied && s.State != StorageError
	}
	// A one-shot command may request its first email before any prompt exists.
	return s.Recovery == EnterEmailCode || s.Recovery == RequestEmailCode ||
		s.Recovery == "" && s.delivery.Revision == 0
}

func (receipt CommandFailure) redirectsToLatestCode(current Snapshot) bool {
	switch receipt.Attempt.Operation {
	case CommandEmail, CommandRequestProfileEmail:
		// A resend stopped at the checkpoint can use the concurrent send.
		// A confirmed send's receipt stays bound to its own delivery.
		return receipt.Attempt.Outcome == NotSubmitted && receipt.Code == FailureSetupChanged &&
			current.acceptsEmailAdvice(receipt.Attempt.Operation)
	case CommandVerify, CommandRegister, CommandResume:
		return receipt.Code == FailureSetupChanged && current.Recovery == EnterEmailCode
	case CommandConfirmProfileEmail:
		return (receipt.Code == FailureSetupChanged || receipt.Code == FailureEmailCodeRejected) &&
			current.PendingEmail.Challenge.ID != "" && current.acceptsEmailAdvice(CommandConfirmProfileEmail)
	}
	return false
}
