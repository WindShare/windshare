package accountcommand

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
)

const (
	secondsPerMinute uint64 = 60
	secondsPerHour   uint64 = 60 * secondsPerMinute
)

func Describe(value account.Snapshot) string {
	switch value.State {
	case account.Registering:
		return fmt.Sprintf("Creating your account · about %d%%", value.RegistrationPermille/10)
	case account.RegistrationRequired:
		return "Create your official relay account in desktop Settings or run wind account register."
	case account.EmailRequired:
		return "Email verification required: wind account email <address>, then wind account verify <code>"
	case account.Pending:
		if !value.Active {
			return "To create an official relay account, run wind account register."
		}
		return "Setting up official-service access…"
	case account.RefreshRequired:
		return "Official-service access needs renewal. Run wind account refresh to renew now."
	case account.Refreshing:
		return "Refreshing account access…"
	case account.Unavailable, account.StorageError, account.Denied:
		// Status already includes the active identity. Only failed commands
		// need to direct the user here to check it.
		message := describeFailure(value.Failure)
		switch value.Failure.Code {
		case account.FailureUnknownAccount, account.FailureInvalidDeviceCredential, account.FailureCredentialRevoked:
			if value.Username == "" {
				return message + " To share without this account, " + humanoutput.ConfigureRelaysGuidance + "."
			}
			return message + " Sign in again with " + loginCommand + "."
		}
		return message
	case account.Ready:
		return describeAllowance(value)
	default:
		return "Account access unavailable."
	}
}

func describeAllowance(value account.Snapshot) string {
	var balance string
	switch value.Allowance {
	case serviceauthority.AllowanceAvailable:
		balance = fmt.Sprintf(
			"%s relay data left · %s of congestion priority left",
			humanoutput.FormatBytesCompactFloor(value.RemainingBytes),
			formatPriorityDuration(value.RemainingPrioritySeconds),
		)
	case serviceauthority.AllowancePrioritySpent:
		balance = humanoutput.FormatBytesCompactFloor(value.RemainingBytes) + " relay data left · 0s of congestion priority left · standard priority"
	case serviceauthority.AllowanceSpent:
		balance = "Daily relay data used up · lowest priority"
	case serviceauthority.AllowanceStale:
		return "Updating relay allowance. Relayed transfers currently have lowest priority."
	default:
		// Fail closed on uninitialized or unrecognized allowance states instead of
		// misreporting them as active balances or claiming a background refresh.
		return "Relay allowance unavailable."
	}
	if !value.ResetAt.IsZero() {
		balance += " · resets " + value.ResetAt.Local().Format("Jan 2 15:04 MST")
	}
	return balance
}

// formatPriorityDuration uses uint64 arithmetic instead of time.Duration to avoid
// int64 nanosecond overflow and omit zero components that time.Duration.String emits.
func formatPriorityDuration(totalSeconds uint64) string {
	if totalSeconds == 0 {
		return "0s"
	}
	hours := totalSeconds / secondsPerHour
	minutes := (totalSeconds % secondsPerHour) / secondsPerMinute
	seconds := totalSeconds % secondsPerMinute

	parts := make([]string, 0, 3)
	if hours > 0 {
		parts = append(parts, strconv.FormatUint(hours, 10)+"h")
	}
	if minutes > 0 {
		parts = append(parts, strconv.FormatUint(minutes, 10)+"m")
	}
	if seconds > 0 {
		parts = append(parts, strconv.FormatUint(seconds, 10)+"s")
	}
	return strings.Join(parts, " ")
}

func IdentityLines(value account.Snapshot) []string {
	if value.Account == "" {
		return nil
	}
	lines := make([]string, 0, 6)
	if value.Profile.Nickname.Value != "" {
		lines = append(lines, "Nickname: "+value.Profile.Nickname.Value)
	}
	if value.Username != "" {
		lines = append(lines, "Username: "+value.Username)
	}
	if value.Profile.Email != "" {
		lines = append(lines, "Email: "+value.Profile.Email)
	}
	if value.PendingEmail.Address != "" {
		lines = append(lines, "Pending email: "+value.PendingEmail.Address)
	}
	lines = append(lines, "Account: "+value.Account, "Credential: "+value.Credential)
	return lines
}
