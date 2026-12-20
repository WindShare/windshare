package relaysetup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/urlhost"
	"github.com/windshare/windshare/engine/relayprofile"
)

const (
	claimSecretBytes        = 32
	operationIDBytes        = 16
	minimumPollIntervalMS   = 1000
	maximumPollIntervalMS   = 30_000
	maximumCheckpointBytes  = 16 * 1024
	maximumOperationIDBytes = 128
	maximumUserCodeBytes    = 128
)

type claimAuthority struct {
	ApprovedConsoleOrigin string            `json:"approved_console_origin,omitempty"`
	RelayConstraint       addressConstraint `json:"relay_address_constraint,omitempty"`
	OperationID           string            `json:"operation_id"`
	RelayURL              string            `json:"relay_url"`
	ConsoleURL            string            `json:"console_url"`
	ClaimSecret           string            `json:"claim_secret"`
}

type setupIntent struct {
	claimAuthority
	ResumeCount      uint64                       `json:"resume_count,omitempty"`
	Node             relayprofile.NodeIdentity    `json:"node,omitzero"`
	GuestAvailable   bool                         `json:"guest_available,omitempty"`
	PublicRelay      serviceauthority.PublicRelay `json:"public_relay,omitempty"`
	ManagedTurn      bool                         `json:"managed_turn,omitempty"`
	RelayRevision    pairingRevision              `json:"relay_revision"`
	OfferedFrontend  string                       `json:"offered_frontend,omitempty"`
	AccountLoginPage string                       `json:"account_login_page,omitempty"`
	DeviceName       string                       `json:"device_name"`
	Operation        Operation                    `json:"operation"`
}

type enrollment struct {
	ID              string        `json:"id"`
	UserCode        string        `json:"user_code"`
	VerificationURL string        `json:"verification_url"`
	ExpiresAt       int64         `json:"expires_at"`
	IntervalMS      int64         `json:"interval_ms"`
	Account         *accountOffer `json:"account,omitempty"`
}
type credential struct {
	Role      relayprofile.CredentialRole `json:"role,omitempty"`
	AccessKey string                      `json:"access_key"`
	ID        string                      `json:"id"`
}

// Only an installation checkpoint can publish a credential.
type setupPhase interface{ stage() string }
type requesting struct{}
type awaiting struct {
	Enrollment enrollment `json:"enrollment"`
}
type installing struct {
	Enrollment enrollment `json:"enrollment"`
	Credential credential `json:"credential"`
}

func (requesting) stage() string { return "requesting" }
func (awaiting) stage() string   { return "awaiting" }
func (installing) stage() string { return "installing" }

// PairingReceipt limits cleanup to one acquisition of a durable enrollment.
// Another client can resume the same operation without changing its phase.
type PairingReceipt struct {
	OperationID string
	ResumeCount uint64
}

func (pending *PendingSetup) receipt() PairingReceipt {
	return PairingReceipt{OperationID: pending.OperationID, ResumeCount: pending.ResumeCount}
}

type PendingSetup struct {
	setupIntent
	phase setupPhase
}

func (pending *PendingSetup) isInitialRequest() bool {
	_, ok := pending.phase.(requesting)
	return ok && pending.ResumeCount == 0
}

func (pending *PendingSetup) matches(request Request) bool {
	if pending == nil || !sameRelay(pending.RelayURL, request.URL) {
		return false
	}
	// Both browser entry points can resume a pairing. An ordinary key import
	// never acquires it, even at the same address.
	return request.AccessKey == "" || (request.ReplaceOperationID != "" && request.ReplaceOperationID == pending.OperationID)
}

func (pending *PendingSetup) enrollment() enrollment {
	switch phase := pending.phase.(type) {
	case awaiting:
		return phase.Enrollment
	case installing:
		return phase.Enrollment
	default:
		return enrollment{}
	}
}
func (pending *PendingSetup) credential() credential {
	if phase, ok := pending.phase.(installing); ok {
		return phase.Credential
	}
	return credential{}
}
func (pending *PendingSetup) withPhase(phase setupPhase) *PendingSetup {
	next := *pending
	next.phase = phase
	return &next
}

func (authority claimAuthority) validAuthority() bool {
	secret, err := base64.RawURLEncoding.DecodeString(authority.ClaimSecret)
	_, destinationErr := authority.consoleDestination()
	return err == nil && len(secret) == claimSecretBytes && destinationErr == nil &&
		authority.OperationID != "" && len(authority.OperationID) <= maximumOperationIDBytes &&
		!strings.ContainsFunc(authority.OperationID, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_'
		})
}

func (pending *PendingSetup) validate() error {
	invalid := errors.New("invalid relay setup checkpoint")
	if !pending.validAuthority() || pending.RelayRevision.profile == "" ||
		(pending.Operation != AddProfile && pending.Operation != AuthorizeDevice) ||
		ValidateDeviceName(pending.DeviceName) != nil ||
		!validLoginPage(pending.RelayURL, pending.AccountLoginPage) {
		return invalid
	}
	console, _ := url.Parse(pending.ConsoleURL)
	candidate := relayprofile.Candidate{PublicURL: pending.RelayURL, Role: pending.credential().Role, AccessKey: pending.credential().AccessKey}
	if candidate.Validate() != nil {
		return invalid
	}
	switch phase := pending.phase.(type) {
	case requesting:
		return nil
	case installing:
		if phase.Credential.ID == "" || phase.Credential.AccessKey == "" {
			return invalid
		}
	case awaiting:
	default:
		return invalid
	}
	approval := pending.enrollment()
	if _, err := pending.offeredLogin(approval.Account); err != nil {
		return invalid
	}
	if !validEnrollment(approval, console) || approval.ExpiresAt <= 0 {
		return invalid
	}
	return nil
}

// validUserCode ensures a relay-supplied device code is a bounded single-line
// display token without terminal, bidi, or line-separator control characters.
func validUserCode(code string) bool {
	if code == "" || len(code) > maximumUserCodeBytes || !utf8.ValidString(code) || strings.TrimSpace(code) != code {
		return false
	}
	return !strings.ContainsFunc(code, isUnsafeControlOrFormatRune)
}

// validEnrollment checks the console origin binding, user code safety, and
// polling bounds shared by live enrollment responses and persisted checkpoints.
func validEnrollment(approval enrollment, console *url.URL) bool {
	if console == nil || strings.Contains(approval.VerificationURL, "\\") || strings.ContainsFunc(approval.VerificationURL, isUnsafeAdvertisedURLRune) {
		return false
	}
	verification, err := url.Parse(approval.VerificationURL)
	if err != nil || verification.User != nil || verification.Scheme != console.Scheme {
		return false
	}
	expected, err := urlhost.Origin(console)
	actual, verifyErr := urlhost.Origin(verification)
	return err == nil && verifyErr == nil && expected == actual &&
		approval.ID != "" && validUserCode(approval.UserCode) &&
		approval.IntervalMS >= minimumPollIntervalMS && approval.IntervalMS <= maximumPollIntervalMS
}

type checkpointDocument struct {
	Intent *setupIntent    `json:"intent,omitempty"`
	Stage  string          `json:"stage"`
	Data   json.RawMessage `json:"data"`
}

func (pending *PendingSetup) MarshalJSON() ([]byte, error) {
	if err := pending.validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(pending.phase)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(checkpointDocument{Intent: &pending.setupIntent, Stage: pending.phase.stage(), Data: data})
	if err == nil && len(encoded) > maximumCheckpointBytes {
		return nil, errors.New("setup checkpoint too large")
	}
	return encoded, err
}
func strictDecode(data []byte, value any) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("checkpoint object is null")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return errors.New("trailing checkpoint data")
	}
	return nil
}
func (disk *checkpointDocument) decode(data []byte) error {
	if len(data) > maximumCheckpointBytes {
		return errors.New("setup checkpoint too large")
	}
	return strictDecode(data, disk)
}

func (pending *PendingSetup) UnmarshalJSON(data []byte) error {
	var disk checkpointDocument
	if err := disk.decode(data); err != nil {
		return err
	}
	return pending.restore(disk)
}

func (pending *PendingSetup) restore(disk checkpointDocument) error {
	if disk.Intent == nil {
		return errors.New("missing relay setup intent")
	}
	pending.setupIntent = *disk.Intent
	var err error
	switch disk.Stage {
	case (requesting{}).stage():
		pending.phase, err = restorePhase[requesting](disk.Data)
	case (awaiting{}).stage():
		pending.phase, err = restorePhase[awaiting](disk.Data)
	case (installing{}).stage():
		pending.phase, err = restorePhase[installing](disk.Data)
	default:
		return errors.New("unknown setup checkpoint stage")
	}
	if err != nil {
		return err
	}
	return pending.validate()
}

func restorePhase[T setupPhase](data []byte) (setupPhase, error) {
	var value T
	if err := strictDecode(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}
