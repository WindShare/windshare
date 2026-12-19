// Package account coordinates official-service credentials outside relay handshakes.
package account

import (
	"context"
	"net/http"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account/internal/challenge"
)

const (
	CacheLoadTimeout = 100 * time.Millisecond
	RequestTimeout   = 8 * time.Second
	// A lost reply should not hold the account operation lock for another full request.
	outcomeCheckTimeout = 2 * time.Second
	// The authority waits up to 15 seconds for the mail provider to accept delivery.
	EmailRequestTimeout = 20 * time.Second
	RefreshInterval     = time.Minute
	TicketRenewalLead   = time.Hour
	PollInterval        = 5 * time.Second
	MinimumRetry        = time.Second
	MaximumRetry        = time.Minute
	TicketMargin        = time.Minute
	maxRateLimitSeconds = 3600
)

type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}
type Store interface {
	Load(context.Context) (Record, error)
	Update(context.Context, func(Record) (Record, error)) (Record, error)
}

type Node struct{ Key [32]byte }
type Config struct {
	URL         string
	Root        [32]byte
	Store       Store
	Client      HTTPClient
	Now         func() time.Time
	ResolveNode func(string) (Node, bool)
	Diagnostics diagnostics.Sink
}

// RefreshOutcome describes what a completed attempt achieved for its caller.
type RefreshOutcome string

const (
	RefreshSucceeded         RefreshOutcome = "refreshed"
	RefreshNeedsRegistration RefreshOutcome = "registration_required"
	RefreshNeedsEmail        RefreshOutcome = "email_required"
	RefreshNeedsEmailCode    RefreshOutcome = "email_code_required"
)

// SelectionState describes local identity only. An installed device can be
// blocked, out of quota or waiting for a new ticket without being signed out.
type SelectionState string

const (
	SelectionUnknown SelectionState = "unknown"
	SignedOut        SelectionState = "signed_out"
	Selected         SelectionState = "selected"
)

type State string

const (
	Pending              State = "pending_setup"
	RegistrationRequired State = "registration_required"
	RegistrationPaused   State = "registration_paused"
	Registering          State = "registering"
	EmailRequired        State = "email_required"
	Ready                State = "ready"
	RefreshRequired      State = "refresh_required"
	Refreshing           State = "refreshing"
	Unavailable          State = "temporarily_unavailable"
	StorageError         State = "storage_error"
	Denied               State = "denied"
)

type Challenge = challenge.Descriptor

// Stage describes the next action when there is no authority challenge.
// Only solved work may persist a solution. Email codes stay in the command.
type RegistrationStep struct {
	Stage        registrationStage `json:"stage,omitempty"`
	Challenge    Challenge         `json:"challenge,omitzero"`
	WorkSolution string            `json:"work_solution,omitempty"`
}
type Snapshot struct {
	Selection                SelectionState             `json:"selection"`
	Active                   bool                       `json:"active"`
	State                    State                      `json:"state"`
	EmailCodePending         bool                       `json:"email_code_pending,omitempty"`
	RegistrationCodeRevision uint64                     `json:"registration_code_revision,omitempty"`
	Account                  string                     `json:"account,omitempty"`
	Credential               string                     `json:"credential,omitempty"`
	Username                 string                     `json:"username,omitempty"`
	Profile                  Profile                    `json:"profile"`
	ProfileReview            ProfileReview              `json:"profile_review,omitzero"`
	PendingEmail             PendingEmail               `json:"pending_email,omitzero"`
	Allowance                serviceauthority.Allowance `json:"allowance"`
	RemainingBytes           uint64                     `json:"remaining_bytes"`
	RemainingPrioritySeconds uint64                     `json:"remaining_priority_seconds"`
	ResetAt                  time.Time                  `json:"reset_at,omitzero"`
	ValidUntil               time.Time                  `json:"valid_until,omitzero"`
	TicketExpires            time.Time                  `json:"ticket_expires,omitzero"`
	RetryAt                  time.Time                  `json:"retry_at,omitzero"`
	RegistrationPermille     uint16                     `json:"registration_permille,omitempty"`
	Recovery                 RecoveryAction             `json:"recovery,omitempty"`
	Failure                  Failure                    `json:"failure,omitzero"`
	// An operator's custom policy label is only for the escaped local share renderer.
	PolicyReason string `json:"-"`
	StorageErr   error  `json:"-"`
	// A visible delivery need not be published. A delayed read must not
	// mistake the session's own projection for evidence of a write.
	setup              registrationKey       `json:"-"`
	registrationCodeID string                `json:"-"`
	delivery           challenge.DeliveryKey `json:"-"`
	deliverySource     deliverySource        `json:"-"`
}

// HasUsableAllowance describes the current selection for display. A spent
// priority budget still allows standard traffic. Relay admission is separate.
func (s Snapshot) HasUsableAllowance() bool {
	return s.Selection == Selected && s.State == Ready &&
		(s.Allowance == serviceauthority.AllowanceAvailable || s.Allowance == serviceauthority.AllowancePrioritySpent)
}

// Equal reports whether two snapshots carry identical wire-visible state,
// excluding paths, operator-defined policy labels and underlying errors.
func (s Snapshot) Equal(other Snapshot) bool {
	s.Failure.Storage.Path, other.Failure.Storage.Path = "", ""
	return s.Selection == other.Selection && s.Active == other.Active &&
		s.State == other.State &&
		s.EmailCodePending == other.EmailCodePending &&
		s.RegistrationCodeRevision == other.RegistrationCodeRevision &&
		s.Account == other.Account &&
		s.Credential == other.Credential &&
		s.Username == other.Username &&
		s.Profile == other.Profile &&
		s.ProfileReview == other.ProfileReview &&
		s.PendingEmail == other.PendingEmail &&
		s.Allowance == other.Allowance &&
		s.RemainingBytes == other.RemainingBytes &&
		s.RemainingPrioritySeconds == other.RemainingPrioritySeconds &&
		s.ResetAt.Equal(other.ResetAt) &&
		s.ValidUntil.Equal(other.ValidUntil) &&
		s.TicketExpires.Equal(other.TicketExpires) &&
		s.RetryAt.Equal(other.RetryAt) &&
		s.RegistrationPermille == other.RegistrationPermille &&
		s.Recovery == other.Recovery && s.Failure == other.Failure
}

type Credential struct {
	Account  [16]byte `json:"account"`
	ID       [16]byte `json:"id"`
	Secret   string   `json:"secret"`
	Username string   `json:"username,omitempty"`
}
type Record struct {
	Issuer       string                       `json:"issuer"`
	SetupSecret  string                       `json:"setup_secret,omitempty"`
	Credential   *Credential                  `json:"credential,omitempty"`
	Profile      Profile                      `json:"profile,omitzero"`
	PendingEmail PendingEmail                 `json:"pending_email,omitzero"`
	Certificate  string                       `json:"certificate,omitempty"`
	Ticket       string                       `json:"ticket,omitempty"`
	Entitlement  serviceauthority.Entitlement `json:"entitlement"`
	Denial       string                       `json:"denial,omitempty"`
	Registration *RegistrationStep            `json:"registration,omitempty"`
	// A delayed reply can arrive after the newer delivery has been consumed.
	RetiredDeliveryRevision uint64 `json:"retired_delivery_revision,omitempty"`
}

type session struct {
	Account     [16]byte                     `json:"account"`
	Credential  [16]byte                     `json:"credential"`
	Secret      string                       `json:"credential_secret"`
	Username    string                       `json:"username"`
	Profile     Profile                      `json:"profile"`
	Certificate string                       `json:"certificate"`
	Ticket      string                       `json:"ticket"`
	ExpiresAt   uint64                       `json:"expires_at"`
	Entitlement serviceauthority.Entitlement `json:"entitlement"`
}
type fault struct {
	Kind       string    `json:"kind"`
	Reason     string    `json:"reason"`
	RetryAfter uint64    `json:"retry_after"`
	Challenge  Challenge `json:"challenge"`
	Profile    Profile   `json:"profile,omitzero"`
}

func (failure *fault) Error() string {
	return "account authority: " + failure.Kind + " " + failure.Reason
}
