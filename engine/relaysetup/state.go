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
	// Only a spelling actually entered for this claim may also name it for
	// cancellation. It is never a destination for installation or revocation.
	InputURL string `json:"input_url,omitempty"`
}

// PairingRevision binds approval to one saved profile. A full import replaces
// the allowed set even when that profile is identical.
type PairingRevision struct {
	ImportID string `json:"import_id,omitempty"`
	Profile  string `json:"profile"`
}

type installTarget struct {
	claimAuthority
	Node            relayprofile.NodeIdentity    `json:"node,omitzero"`
	PublicRelay     serviceauthority.PublicRelay `json:"public_relay,omitempty"`
	ManagedTurn     bool                         `json:"managed_turn,omitempty"`
	RelayRevision   PairingRevision              `json:"relay_revision"`
	OfferedFrontend string                       `json:"offered_frontend,omitempty"`
}

type enrollment struct {
	ID, UserCode, VerificationURL string
	ExpiresAt, IntervalMS         int64
	Account                       *accountOffer
}

type credential struct {
	Role      relayprofile.CredentialRole `json:"role,omitempty"`
	AccessKey string                      `json:"access_key"`
	ID        string                      `json:"id"`
}

// Browser-only data never enters a storage transaction.
type browserPairing struct {
	installTarget
	GuestAvailable   bool
	DeviceName       string
	AccountLoginPage string
	Enrollment       enrollment
}

func (authority claimAuthority) validAuthority() bool {
	if authority.InputURL != "" && !authority.validInputURL() {
		return false
	}
	secret, err := base64.RawURLEncoding.DecodeString(authority.ClaimSecret)
	_, destinationErr := authority.consoleDestination()
	return err == nil && len(secret) == claimSecretBytes && destinationErr == nil &&
		validOperationID(authority.OperationID)
}

func validOperationID(id string) bool {
	return id != "" && len(id) <= maximumOperationIDBytes &&
		!strings.ContainsFunc(id, func(c rune) bool {
			return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_'
		})
}

func (pending *installationRecord) validate() error {
	if !pending.validAuthority() || pending.RelayRevision.Profile == "" || pending.EnrollmentID == "" || pending.Credential.ID == "" || pending.Credential.AccessKey == "" {
		return errors.New("invalid relay installation")
	}
	return pending.profile(pending.Credential).Validate()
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
// polling bounds before displaying the approval link.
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

// Keep only what is needed to confirm activation or revoke an interrupted
// installation. Browser codes, sign-in links and invitations never reach disk.
type installationRecord struct {
	installTarget
	Generation   uint64     `json:"generation"`
	EnrollmentID string     `json:"enrollment_id"`
	Credential   credential `json:"credential"`
}

type checkpointDocument struct {
	Installation *installationRecord `json:"installation,omitempty"`
	Revocation   *revocation         `json:"revocation,omitempty"`
}

func encodeRecord(record checkpointDocument) ([]byte, error) {
	data, err := json.Marshal(record)
	if len(data) > maximumCheckpointBytes {
		return nil, errors.New("installation record too large")
	}
	return data, err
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
