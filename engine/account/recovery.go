package account

// RecoveryAction is advice for one receipt or one current state. It never
// authorizes a retry, a change of account, or a different share attribution.
type RecoveryAction string

const (
	FinishLogin         RecoveryAction = "finish_login"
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
	case Denied, StorageError:
	default:
		return ""
	}
	return s.failureRecovery(s.Failure)
}

// ResolveCommandFailure binds the receipt once. Both the initial projection and
// subsequent observations use the original owner, even if notifications coalesce.
func ResolveCommandFailure(err error, current Snapshot) CommandFailure {
	receipt := describeCommandFailure(err)
	return receipt.resolve(current)
}

func (receipt CommandFailure) resolve(current Snapshot) CommandFailure {
	if receipt.Storage.Kind == StorageCommitUnknown && current.Selection == SelectionUnknown {
		receipt.Recovery = CheckAccount
		return receipt
	}
	if receipt.proposed.account != "" && current.selectionKey() == receipt.proposed {
		receipt.owner = commandOwner{scope: deviceOwner, device: receipt.proposed}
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
	case receipt.owner.loginID != "":
		switch current.PendingLogin.ID {
		case "":
			receipt.Recovery = SignInAgain
		case receipt.owner.loginID:
			receipt.Recovery = FinishLogin
		default:
			receipt.Recovery = CheckAccount
		}
	case receipt.owner.deliveryID != "":
		active := current.deliveryID(receipt.Attempt.Operation)
		switch {
		case active == "":
			receipt.Recovery = RequestEmailCode
		case active != receipt.owner.deliveryID:
			receipt.Recovery = CheckAccount
		case current.storedDeliveryID == active:
			receipt.Recovery = EnterEmailCode
		default:
			receipt.Recovery = UseSessionCode
		}
	default:
		receipt.Recovery = commandRecovery(receipt, current)
		switch receipt.Recovery {
		case EnterEmailCode, RequestEmailCode, CheckDelivery:
			receipt.owner.deliveryID = current.deliveryID(receipt.Attempt.Operation)
		}
	}
	return receipt
}

// A delayed read establishes what is visible, never that the directory sync
// succeeded. The device or delivery must match the proposed write exactly.
func (receipt CommandFailure) settleWrite(current Snapshot) CommandFailure {
	switch {
	case receipt.proposed.account != "" && current.selectionKey() == receipt.proposed,
		receipt.owner.deliveryID != "" && receipt.owner.deliveryID == current.storedDeliveryID:
		receipt.Storage.Kind = StorageDurabilityUncertain
	default:
		// An edit to the same device cannot be proved by its identity alone.
		receipt.Storage.Kind = StorageWriteFailed
	}
	receipt.proposed = selectionKey{}
	receipt.Effect = receipt.Attempt.effect(receipt.Failure)
	return receipt
}

// A different setup can retire an operation without anyone signing in.
// Never present its code or account lookup as a way to finish the old setup.
func (receipt CommandFailure) retire(current Snapshot) CommandFailure {
	changedSetup := receipt.owner.scope == registrationOwner && current.Selection == SignedOut
	if receipt.Storage.Kind == StorageCommitUnknown {
		receipt.Storage = StorageFailure{}
		receipt.proposed = selectionKey{}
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
		receipt.Recovery = ""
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
			if current.reviewPending(op) {
				return CheckChange
			}
			// The delivery may have been replaced during the outcome check.
			// Preserve the unknown result without reviving the obsolete form.
			return ""
		case CommandRequestProfileEmail, CommandEmail:
			return CheckDelivery
		case CommandLogin:
			return RetryLater
		}
	case Confirmed:
		if receipt.Effect == AwaitingSave && (op == CommandVerify || op == CommandRegister || op == CommandResume) {
			return ResumeRegistration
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
	if receipt.Code == FailureEmailCodeIncorrect {
		if op == CommandVerify && !current.EmailCodePending || op == CommandConfirmProfileEmail && current.PendingEmail.Challenge.ID == "" {
			return RequestEmailCode
		}
	}
	if receipt.Code == FailureSetupChanged && (current.State == EmailRequired || current.State == Denied) {
		// Another process may already have delivered the code we need.
		return current.Recovery
	}
	if op == CommandResume && (receipt.Code == FailureUnreachable || receipt.Code == FailureTimeout) {
		return CheckRegistration
	}
	if op == CommandConfirmProfileEmail && (receipt.Code == FailureSetupChanged || receipt.Code == FailureEmailCodeRejected) {
		// A different delivery won the race. Asking for more mail would
		// invalidate the new code too.
		if current.PendingEmail.Challenge.ID != "" {
			return EnterEmailCode
		}
		if receipt.Code == FailureSetupChanged {
			return CheckAccount
		}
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
		if s.Username != "" || s.unsavedPasswordChange {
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
	case FailureRateLimited, FailureTimeout, FailureOperation:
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
	if receipt.SelectionChanged {
		return receipt
	}
	if receipt.Storage.Kind == StorageCommitUnknown {
		return receipt.resolve(current)
	}
	if current.Selection == SelectionUnknown {
		return receipt
	}
	if !receipt.owner.matches(current) {
		return receipt.retire(current)
	}
	op := receipt.Attempt.Operation
	switch receipt.Recovery {
	case FinishLogin:
		if current.PendingLogin.ID == "" || receipt.owner.loginID != current.PendingLogin.ID {
			receipt.Recovery = ""
		}
	case EnterEmailCode, UseSessionCode, RequestEmailCode, CheckDelivery:
		receipt.Recovery = receipt.deliveryFollowUp(current)
	case CheckChange:
		if !current.reviewPending(op) {
			receipt.Recovery = ""
			if current.State == Denied || current.State == StorageError {
				// A shared renewal can finish after the original outcome check.
				// Explain why the unresolved edit can no longer be checked.
				receipt.Failure = current.Failure
				receipt.Recovery = current.Recovery
			}
		}
	case CheckRegistration, ResumeRegistration:
		if current.Recovery != CheckRegistration && current.Recovery != ResumeRegistration {
			receipt.Recovery = ""
		} else {
			receipt.Recovery = current.Recovery
		}
	case WaitForRetry:
		if current.Recovery != WaitForRetry || !current.Failure.sameCause(receipt.Failure) {
			receipt.Recovery = ""
		}
	}
	return receipt
}

func (receipt CommandFailure) deliveryFollowUp(current Snapshot) RecoveryAction {
	op := receipt.Attempt.Operation
	if op == CommandRequestProfileEmail || op == CommandConfirmProfileEmail {
		if current.State == Denied || current.State == StorageError {
			return ""
		}
	} else if current.Recovery != EnterEmailCode && current.Recovery != RequestEmailCode {
		return ""
	}
	active := current.deliveryID(op)
	if active != receipt.owner.deliveryID {
		// Only expiration of our own confirmed delivery calls for another
		// email. A replacement belongs to the new workflow.
		if active == "" && receipt.Attempt.Outcome == Confirmed {
			return RequestEmailCode
		}
		return ""
	}
	if receipt.Recovery == UseSessionCode && active != "" && current.storedDeliveryID == active {
		return EnterEmailCode
	}
	return receipt.Recovery
}
