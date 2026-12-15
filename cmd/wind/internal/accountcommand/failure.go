package accountcommand

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net"
	"os"
	"syscall"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/serviceauthority"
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
	"email_code_rejected":         "The code is invalid or has expired. Run " + command.Name + " account email <address> to request a new one.",
	"rate_limited":                "Too many attempts. Try again later.",
	"invalid_account_input":       "Check the details you entered and try again.",
	"account_denied":              "The account service denied this request.",
	"account_changed":             "The active account changed. Run wind account status to check it.",
	"account_service_unreachable": "Could not reach the account service. Check your network or proxy settings and try again.",
	"account_storage_error":       "Local account file cannot be read or is invalid. Back it up, then repair or remove it and retry.",
}

// failureMessage keeps locally authored messages (for example "account setup is
// still pending") verbatim and replaces only errors the account service
// classifies, whose raw text would otherwise leak "account authority: denied
// credentials" or a Go transport error carrying the service URL.
func failureMessage(err error) string {
	code := account.CommandErrorCode(err)
	message, ok := failureMessages[code]
	if !ok {
		return err.Error()
	}
	switch code {
	case "account_service_unreachable":
		if reason := unreachableReason(err); reason != "" {
			message += " (" + reason + ")"
		}
	case "account_storage_error":
		message = storageMessage(err, message)
	}
	return message
}

// storageMessage never suggests deleting a file whose contents may be the only
// copy of the credentials, and names a file only when the error carries its path.
func storageMessage(err error, fallback string) string {
	message := fallback
	switch {
	case errors.Is(err, serviceauthority.ErrSignature):
		message = "Local account file failed signature or issuer verification. Back it up and check that it belongs to this service; removing it discards its credentials."
	case errors.Is(err, os.ErrPermission):
		message = "Local account file cannot be read (permission denied). Check its permissions and retry."
	}
	// Only a filesystem error carries a path we can trust; invalid-content
	// errors do not name the file, so none is guessed.
	if pathError, found := errors.AsType[*fs.PathError](err); found && pathError.Path != "" {
		message += " File: " + pathError.Path
	}
	return message
}

// unreachableReason names the kind of transport failure from the error's type
// alone. The text is fixed so the service URL, host, proxy address and any
// credentials embedded in them can never reach the output; an unrecognized
// failure yields no reason.
func unreachableReason(err error) string {
	if opError, ok := errors.AsType[*net.OpError](err); ok && opError.Op == "proxyconnect" {
		return "proxy error"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "DNS lookup failed"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "TLS certificate error"
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return "TLS certificate error"
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return "TLS certificate error"
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return "TLS certificate error"
	}
	if timeout, ok := errors.AsType[net.Error](err); (ok && timeout.Timeout()) || errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok && (errno == syscall.ECONNREFUSED || uintptr(errno) == 10061) { // 10061 is Windows WSAECONNREFUSED
		return "connection refused"
	}
	return ""
}
