package accountcommand

import (
	"errors"
	"fmt"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/engine/account"
)

// Only the CLI can opt a local diagnostic (such as a terminal failure) into
// verbatim output. Unknown service errors can contain URLs or proxy credentials.
type localMessage string

func (message localMessage) Error() string { return string(message) }

const (
	requestCode   = "Run " + command.Name + " account email <address> to request a new code."
	verifyCommand = command.Name + " account verify <code>"
	loginCommand  = command.Name + " account login <username>"
	checkAccount  = "Run " + command.Name + " account status to check the active account."
)

var failureMessages = map[account.FailureCode]string{
	account.FailureInvalidLogin:              "Check your username and password and try again.",
	account.FailureInvalidDeviceCredential:   "This device's credential is invalid.",
	account.FailureCredentialRevoked:         "This device's credential was revoked.",
	account.FailureAccountBlocked:            "This account is blocked from using the official relay.",
	account.FailureUnknownAccount:            "The service does not recognize this account.",
	account.FailureCredentialOwner:           "That credential belongs to another account.",
	account.FailureUsernameTaken:             "This username is taken. Choose another.",
	account.FailureEmailTaken:                "This email address is already linked to another account.",
	account.FailureEmailRegistrationDisabled: "Email registration is currently disabled.",
	account.FailureInvalidEmail:              "Enter a valid email address.",
	account.FailureUnsupportedEmail:          "This email domain is unsupported. Try another provider.",
	account.FailureRegistrationUnavailable:   humanoutput.EmailRegistrationUnavailable,
	account.FailureEmailDeliveryRefused:      "Could not send a code to this address.",
	account.FailureEmailDeliveryUnavailable:  "The verification email could not be sent.",
	account.FailureEmailDeliveryTimeout:      "Sending timed out. Ignore any code from this request.",
	account.FailureEmailCodeIncorrect:        "The code is incorrect.",
	account.FailureEmailCodeRejected:         "The code is invalid or has expired.",
	account.FailureEmailRequired:             "Email verification required.",
	account.FailureAlreadyRegistered:         "This account is already registered.",
	account.FailureSetupChanged:              "Account setup changed.",
	account.FailureSetupExpired:              "Account setup expired.",
	account.FailureRateLimited:               "Too many attempts.",
	account.FailureInvalidInput:              "Check the details you entered and try again.",
	account.FailureDenied:                    "The account service denied this request.",
	account.FailureAccountChanged:            "The active account changed.",
	account.FailureCanceled:                  "Account request cancelled.",
	account.FailureTimeout:                   "The account operation timed out.",
	account.FailureOperation:                 "The account operation failed.",
}

func outcomeMessage(attempt account.Attempt) string {
	if attempt.Operation == account.CommandRefresh || (attempt.Operation == account.CommandResume && attempt.Outcome == account.Unconfirmed) {
		return ""
	}
	if attempt.Outcome == account.Unconfirmed {
		if attempt.Operation == account.CommandEmail || attempt.Operation == account.CommandRequestProfileEmail {
			return "Could not confirm whether the verification email was sent."
		}
		return "Could not confirm whether the request took effect."
	}
	if attempt.Outcome != account.Confirmed {
		return ""
	}
	switch attempt.Operation {
	case account.CommandPassword:
		return "The service updated your username and password."
	case account.CommandRevoke, account.CommandRevokeCurrent:
		return "The service revoked the credential."
	case account.CommandNickname:
		return "The service updated your nickname."
	case account.CommandConfirmProfileEmail:
		return "The service updated your email address."
	case account.CommandEmail, account.CommandRequestProfileEmail:
		return "The service sent the verification email."
	case account.CommandRegister, account.CommandVerify, account.CommandResume:
		return "The service issued an account credential."
	case account.CommandLogin:
		return "The service accepted your sign-in."
	}
	return ""
}

func failureMessage(err error, snapshot account.Snapshot) string {
	if message, ok := errors.AsType[localMessage](err); ok {
		return message.Error()
	}
	receipt := account.ResolveCommandFailure(err, snapshot)
	// A terminal still needs a next step when the old form has gone away.
	// Only the current setup can supply it.
	if receipt.Feedback == account.FeedbackRetired && snapshot.Recovery == account.EnterEmailCode {
		return withRecovery("Use the latest verification email.", snapshot.Recovery, snapshot.RetryAt)
	}
	message := describeFailure(receipt.Failure, receipt.Attempt.Operation)
	if receipt.Effect == account.LoginNotSaved && !receipt.SelectionChanged {
		message += " " + unsavedLoginMessage(snapshot)
	}
	if receipt.Attempt.Operation == account.CommandLogin && receipt.Effect == account.ChangeApplied && !receipt.SelectionChanged {
		message = fmt.Sprintf("Signed in. Account %s is now selected for new shares on official relays. %s", snapshot.Account, message)
	} else if change := outcomeMessage(receipt.Attempt); change != "" {
		message = change + " " + message
	}
	if receipt.SelectionChanged && receipt.Code != account.FailureAccountChanged {
		message += " " + failureMessages[account.FailureAccountChanged]
	}
	if receipt.Recovery == account.RetryLater && receipt.RetryAfterSeconds > 0 {
		return message + " Try again in " + formatDuration(receipt.RetryAfterSeconds) + "."
	}
	if receipt.Recovery == account.EnterEmailCode && receipt.Attempt.Outcome == account.Rejected &&
		(receipt.Attempt.Operation == account.CommandEmail || receipt.Attempt.Operation == account.CommandRequestProfileEmail) {
		if receipt.Code == account.FailureRegistrationUnavailable {
			message = "New registration codes are temporarily unavailable."
		}
		return message + " Try your previous code with " + verifyCommand + "."
	}
	if receipt.Code == account.FailureEmailDeliveryRefused && receipt.Recovery == account.RequestEmailCode {
		message += " Check the address or try again later."
	}
	return withRecovery(message, receipt.Recovery, snapshot.RetryAt)
}

func unsavedLoginMessage(snapshot account.Snapshot) string {
	const unsaved = "Sign-in did not finish. "
	switch snapshot.Selection {
	case account.SignedOut:
		return unsaved + "This device is still signed out."
	case account.Selected:
		if snapshot.HasUsableAllowance() {
			return unsaved + fmt.Sprintf("New shares on official relays still use the previous sign-in for account %s.", snapshot.Account)
		}
		return unsaved + fmt.Sprintf("Account %s is still selected with its previous device credential.", snapshot.Account)
	default:
		return unsaved + "The current account could not be confirmed."
	}
}

var recoveryMessages = map[account.RecoveryAction]string{
	account.SignInAgain:        "Sign in again with " + loginCommand + ".",
	account.UseNewPassword:     "Try signing in with your new username and password using " + loginCommand + ".",
	account.SignInIfConfigured: "If you set a password, sign in with " + loginCommand + ". You can also switch accounts. To use another relay, " + humanoutput.ConfigureRelaysGuidance + ".",
	account.CheckAccount:       checkAccount,
	account.CheckChange:        "Refresh the account and check the updated profile before trying again.",
	account.CheckDevice:        "Run " + command.Name + " account refresh to check this device's access.",
	account.RetryRevocation:    "Run " + command.Name + " account revoke <credential> again with the same credential ID. You do not need access to the other device.",
	account.CheckDelivery:      "If you cannot use a previous code, request a new one with " + command.Name + " account email <address>.",
	// A new CLI invocation cannot access this process's in-memory delivery.
	account.UseSessionCode:      "After fixing storage, request a new code with " + command.Name + " account email <address>.",
	account.EnterEmailCode:      "Enter the code with " + verifyCommand + ".",
	account.RequestEmailCode:    requestCode,
	account.CheckRegistration:   "Run " + command.Name + " account resume to check whether registration is complete.",
	account.RestartRegistration: "Run " + command.Name + " account register again.",
	account.ResumeRegistration:  "After fixing local storage, run " + command.Name + " account resume to finish setup on this device.",
	account.RetryLater:          "Try again later.",
	account.WaitForRetry:        "WindShare will retry automatically.",
}

func withRecovery(message string, action account.RecoveryAction, scheduled time.Time) string {
	if action == account.WaitForRetry && scheduled.After(time.Now()) {
		return message + " WindShare will retry automatically at " + scheduled.Local().Format(time.TimeOnly) + "."
	}
	if next := recoveryMessages[action]; next != "" {
		return message + " " + next
	}
	return message
}

func describeFailure(failure account.Failure, operation account.Operation) string {
	message := failureCause(failure, operation)
	if failure.Code != account.FailureStorage && failure.Storage.Kind != "" {
		message += " " + describeStorage(failure.Storage)
	}
	return message
}

func failureCause(failure account.Failure, operation account.Operation) string {
	switch failure.Code {
	case account.FailureRateLimited:
		// A shared network can exhaust the registration limit before a user's first attempt.
		switch operation {
		case account.CommandRegister, account.CommandEmail, account.CommandVerify, account.CommandResume:
			return "Registration is temporarily limited."
		}
	case account.FailureStorage:
		return describeStorage(failure.Storage)
	case account.FailureUnreachable:
		return connectionMessage(failure.ConnectionIssue)
	case account.FailureServiceResponse:
		return serviceProblem(failure)
	}

	if message := failureMessages[failure.Code]; message != "" {
		return message
	}
	return failureMessages[account.FailureOperation]
}

func serviceProblem(failure account.Failure) string {
	switch {
	case failure.HTTPStatus != 0:
		return fmt.Sprintf("The account service returned HTTP %d.", failure.HTTPStatus)
	case failure.ResponseIssue == account.ResponseExpired:
		return "The service returned an expired or not yet valid authorization. Check your system clock."
	default:
		return "The account service returned an invalid response."
	}
}

func describeStorage(storage account.StorageFailure) string {
	var message string
	switch storage.Kind {
	case account.StorageLockTimeout:
		message = "Timed out waiting for access to the local account file. Wait for other account operations to finish."
	case account.StorageTimeout:
		message = "Access to the local account file timed out."
	case account.StorageIssuerMismatch:
		message = "The local account file belongs to another service. Keep the file and check your service configuration."
	case account.StorageSignature:
		message = "The local account file failed signature verification. Keep a backup and check the service configuration."
	case account.StorageWrongType:
		message = "Check the local account file path. It must point to a regular file."
	case account.StorageInvalid:
		message = "The local account file is invalid. Back it up before repairing it or restoring a known good copy."
	case account.StorageReadDenied:
		message = "Permission denied reading the local account file. Check its read permissions."
	case account.StorageWriteDenied:
		message = "Permission denied saving the local account file. Check write permissions on the file and its directory."
	case account.StorageFull:
		message = "Could not save the local account file. Free some disk space."
	case account.StorageDurabilityUncertain:
		message = "The local change may be lost after a system crash. Check the storage device."
	case account.StorageCommitUnknown:
		message = "Could not confirm which account is active. Check the account file and its permissions."
	case account.StorageWriteFailed:
		message = "Could not save the local account file. Check the file and its directory."
	default:
		message = "Could not read the local account file. Check the path and permissions."
	}
	if storage.Path != "" {
		message += " Path: " + terminalcanvas.EscapeText(storage.Path)
	}
	return message
}

func connectionMessage(issue account.ConnectionIssue) string {
	switch issue {
	case account.ConnectionProxyAuth:
		return humanoutput.ProxyAuthRequired
	case account.ConnectionProxyCertificate:
		return humanoutput.ProxyCertificateInvalid
	case account.ConnectionProxyConfig:
		return humanoutput.InvalidProxySettings
	case account.ConnectionProxy:
		return "Could not connect through the proxy. Check your proxy settings."
	case account.ConnectionDNS:
		return "DNS lookup failed for the account service. Check your network and DNS settings."
	case account.ConnectionTLS:
		return "Could not verify the account service's TLS certificate. Check your system clock and network settings."
	case account.ConnectionTimeout:
		return "The account service request timed out. Check your connection."
	case account.ConnectionRefused:
		return "The connection to the account service was refused. Check your network or proxy settings."
	default:
		return "Could not reach the account service. Check your network or proxy settings."
	}
}
