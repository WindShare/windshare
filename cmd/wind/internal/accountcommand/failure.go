package accountcommand

import (
	"errors"
	"fmt"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/engine/account"
)

// Only the CLI can opt a local diagnostic (such as a terminal failure) into
// verbatim output. Unknown service errors can contain URLs or proxy credentials.
type localMessage string

func (message localMessage) Error() string { return string(message) }

const (
	requestCode  = "Run " + command.Name + " account email <address> to request a new code."
	loginAgain   = "If you have a username, sign in again with " + command.Name + " account login <username>."
	checkAccount = "Run " + command.Name + " account status to check the active account."
)

var failureMessages = map[account.FailureCode]string{
	account.FailureInvalidLogin:              "Check your username and password and try again.",
	account.FailureInvalidDeviceCredential:   "This device's credential is invalid. " + loginAgain,
	account.FailureCredentialRevoked:         "This device's credential was revoked. " + loginAgain,
	account.FailureAccountBlocked:            "This account is blocked from using the official relay.",
	account.FailureUnknownAccount:            "The service does not recognize this account. " + checkAccount,
	account.FailureCredentialOwner:           "That credential belongs to another account. " + checkAccount,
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
	account.FailureRateLimited:               "Too many attempts. Try again later.",
	account.FailureInvalidInput:              "Check the details you entered and try again.",
	account.FailureDenied:                    "The account service denied this request.",
	account.FailureAccountChanged:            "The active account changed. " + checkAccount,
	account.FailureTimeout:                   "The account operation timed out. Try again.",
	account.FailureOperation:                 "The account operation failed. Try again later.",
}

func failureMessage(err error) string {
	if message, ok := errors.AsType[localMessage](err); ok {
		return message.Error()
	}
	code := account.CommandErrorCode(err)
	switch code {
	case account.FailureStorage:
		return storageMessage(err)
	case account.FailureUnreachable:
		return connectionMessage(account.DescribeConnectionIssue(err))
	case account.FailureServiceResponse:
		if status, ok := errors.AsType[account.HTTPStatusError](err); ok {
			return fmt.Sprintf("The account service returned HTTP %d. Try again later.", status)
		}
		return "The account service returned an invalid response. Try again later."
	}

	message := failureMessages[code]
	if message == "" {
		message = failureMessages[account.FailureOperation]
	}
	// An explicit refusal is still authoritative if updating the shared file fails.
	if storage, ok := account.DescribeStorageFailure(err); ok {
		message += " " + describeStorage(storage)
	} else if code != account.FailureAccountChanged && errors.Is(err, account.ErrSuperseded) {
		message += " " + failureMessages[account.FailureAccountChanged]
	}
	return message
}

func storageMessage(err error) string {
	storage, _ := account.DescribeStorageFailure(err)
	return describeStorage(storage)
}

func describeStorage(storage account.StorageFailure) string {
	var message string
	switch storage.Kind {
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
		message = "Permission denied saving account changes. Check write permissions on the file and its directory."
	case account.StorageFull:
		message = "Could not save account changes. Free some disk space and retry."
	case account.StorageWriteFailed:
		message = "Could not save account changes. Check the local account file and its directory."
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
		return "The account service request timed out. Check your connection and retry."
	case account.ConnectionRefused:
		return "The connection to the account service was refused. Check your network or proxy settings."
	default:
		return "Could not reach the account service. Check your network or proxy settings and try again."
	}
}
