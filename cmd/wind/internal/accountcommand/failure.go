package accountcommand

import "github.com/windshare/windshare/engine/account"

// failureMessages mirrors the desktop account dialog's recovery wording for the
// stable account.CommandErrorCode values, so both clients tell the user which
// input to correct instead of exposing authority protocol or transport details.
// Codes absent here ("account_operation_failed") carry no recoverable meaning.
var failureMessages = map[string]string{
	"invalid_credentials":         "Check your username and password and try again.",
	"username_taken":              "This username is taken. Choose another.",
	"email_taken":                 "This email address is already linked to another account.",
	"email_registration_disabled": "Registering with an email address is currently disabled.",
	"invalid_nickname":            "Enter a single-line nickname of 1–32 characters.",
	"nickname_cooldown":           "You can change your nickname once every 30 days.",
	"invalid_email":               "Enter a valid email address.",
	"unsupported_email":           "This email domain is unsupported. Try another provider.",
	"email_delivery_unavailable":  "The verification email could not be sent. Try again later.",
	"email_code_incorrect":        "The code is incorrect. Check it and try again.",
	"email_code_rejected":         "The code is invalid or has expired. Request a new one.",
	"rate_limited":                "Too many attempts. Try again later.",
	"invalid_account_input":       "Check the details you entered and try again.",
	"account_denied":              "This device was denied access to the official relay.",
	"account_changed":             "The active account changed. Run wind account status to check it.",
	"account_service_unreachable": "The official relay account service is unavailable.",
	"account_storage_error":       "Local account file cannot be read or is invalid. Repair or remove it, then retry.",
}

// failureMessage keeps locally authored messages (for example "account setup is
// still pending") verbatim and replaces only errors the account service
// classifies, whose raw text would otherwise leak "account authority: denied
// credentials" or a Go transport error carrying the service URL.
func failureMessage(err error) string {
	if message, ok := failureMessages[account.CommandErrorCode(err)]; ok {
		return message
	}
	return err.Error()
}
