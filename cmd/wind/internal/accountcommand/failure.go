package accountcommand

import (
	"errors"
	"fmt"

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
	requestCode  = "Run " + command.Name + " account email <address> to request a new code."
	loginCommand = command.Name + " account login <username>"
	checkAccount = "Run " + command.Name + " account status to check the active account."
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
	account.FailureEmailDeliveryUnavailable:  "The verification email could not be sent. Try again later.",
	account.FailureEmailCodeIncorrect:        "The code is incorrect. Check it and try again.",
	account.FailureEmailCodeRejected:         "The code is invalid or has expired. " + requestCode,
	account.FailureEmailRequired:             requestCode,
	account.FailureAlreadyRegistered:         "This account is already registered. " + checkAccount,
	account.FailureSetupChanged:              "Account setup changed. Run " + command.Name + " account register again.",
	account.FailureSetupExpired:              "Account setup expired. Run " + command.Name + " account register again.",
	account.FailureRateLimited:               "Too many attempts.",
	account.FailureInvalidInput:              "Check the details you entered and try again.",
	account.FailureDenied:                    "The account service denied this request.",
	account.FailureAccountChanged:            "The active account changed. " + checkAccount,
	account.FailureTimeout:                   "The account operation timed out.",
	account.FailureOperation:                 "The account operation failed.",
}

var confirmedChanges = map[account.ChangeOutcome]string{
	account.PasswordChanged:   "The service updated your username and password.",
	account.CredentialRevoked: "The service revoked the credential.",
	account.NicknameChanged:   "The service updated your nickname.",
	account.EmailChanged:      "The service updated your email address.",
	account.VerificationSent:  "The service sent the verification email.",
	account.AccountIssued:     "The service issued an account credential.",
	account.LoginAuthorized:   "The service accepted your sign-in.",
}

func failureMessage(err error, snapshot account.Snapshot) string {
	if message, ok := errors.AsType[localMessage](err); ok {
		return message.Error()
	}
	receipt := account.DescribeCommandFailure(err)
	message := describeFailure(receipt.Failure)
	if receipt.Change == account.ChangeUnconfirmed {
		return "Could not confirm whether the change took effect. Check the account before trying again. " + message
	}
	if change := confirmedChanges[receipt.Change]; change != "" {
		message = change + " " + message
	}
	if receipt.SelectionChanged {
		if receipt.Code != account.FailureAccountChanged {
			message += " " + failureMessages[account.FailureAccountChanged]
		}
		return message
	}
	if receipt.Code == account.FailureCredentialOwner {
		return message + " " + checkAccount
	}
	return withRecovery(message, receipt.Failure, snapshot)
}

func withRecovery(message string, failure account.Failure, snapshot account.Snapshot) string {
	switch failure.Code {
	case account.FailureTimeout, account.FailureOperation, account.FailureRateLimited:
		return message + " Try again later."
	case account.FailureServiceResponse:
		if failure.ResponseIssue != account.ResponseExpired {
			return message + " Try again later."
		}
	case account.FailureUnknownAccount, account.FailureInvalidDeviceCredential, account.FailureCredentialRevoked:
		if snapshot.Username == "" {
			return message + " To share without this account, " + humanoutput.ConfigureRelaysGuidance + "."
		}
		return message + " Sign in again with " + loginCommand + "."
	}
	return message
}

func describeFailure(failure account.Failure) string {
	message := failureCause(failure)
	if failure.Code != account.FailureStorage && failure.Storage.Kind != "" {
		message += " " + describeStorage(failure.Storage)
	}
	return message
}

func failureCause(failure account.Failure) string {
	switch failure.Code {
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
