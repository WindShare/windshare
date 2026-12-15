package accountcommand

import (
	"errors"
	"io/fs"

	"github.com/windshare/windshare/engine/account"
)

// failureMessages mirrors the desktop account dialog's recovery wording for the
// stable account.CommandErrorCode values, so both clients tell the user which
// input to correct instead of exposing authority protocol or transport details.
// Codes absent here ("account_operation_failed") carry no recoverable meaning.
// invalid_nickname and nickname_cooldown are deliberately omitted: the CLI has
// no nickname command, so it can never return them. The service URL and the raw
// transport error are never printed because they can embed proxy credentials.
var failureMessages = map[string]string{
	"invalid_credentials":         "Check your username and password and try again.",
	"username_taken":              "This username is taken. Choose another.",
	"email_taken":                 "This email address is already linked to another account.",
	"email_registration_disabled": "Registering with an email address is currently disabled.",
	"invalid_email":               "Enter a valid email address.",
	"unsupported_email":           "This email domain is unsupported. Try another provider.",
	"email_delivery_unavailable":  "The verification email could not be sent. Try again later.",
	"email_code_incorrect":        "The code is incorrect. Check it and try again.",
	"email_code_rejected":         "The code is invalid or has expired. Request a new one.",
	"rate_limited":                "Too many attempts. Try again later.",
	"invalid_account_input":       "Check the details you entered and try again.",
	"account_denied":              "The account service denied this request.",
	"account_changed":             "The active account changed. Run wind account status to check it.",
	"account_service_unreachable": "Could not reach the account service. Check your network or proxy settings and try again.",
	"account_storage_error":       "Local account file cannot be read or is invalid. Repair or remove it, then retry.",
}

// failureMessage keeps locally authored messages (for example "account setup is
// still pending") verbatim and replaces only errors the account service
// classifies, whose raw text would otherwise leak "account authority: denied
// credentials" or a Go transport error carrying the service URL.
func failureMessage(err error) string {
	code := account.CommandErrorCode(err)
	if message, ok := failureMessages[code]; ok {
		// Only a filesystem error carries a path we can trust; invalid-content
		// errors do not name the file, so none is guessed.
		if pathError, found := errors.AsType[*fs.PathError](err); found && code == "account_storage_error" && pathError.Path != "" {
			return message + " File: " + pathError.Path
		}
		return message
	}
	return err.Error()
}
