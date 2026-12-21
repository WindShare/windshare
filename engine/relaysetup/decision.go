package relaysetup

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"
)

// A plain add may discover unfinished work. Once a user acts on a displayed
// installation, the choice belongs only to that attempt, across CLI and desktop.
type InstallationDecision struct {
	Action  InstallationAction `json:"installation_action,omitempty"`
	Attempt string             `json:"attempt,omitempty"`
}

type InstallationAction string

const (
	ResumeInstallation  InstallationAction = "resume"
	RestartInstallation InstallationAction = "restart"
	ReplaceInstallation InstallationAction = "replace"
	AbandonInstallation InstallationAction = "abandon"
)

var errInvalidDecision = errors.New("invalid relay installation decision")

func (choice InstallationDecision) ValidateInstallation(hasKey, guest bool) error {
	if choice.Action == "" {
		if choice.Attempt != "" {
			return errInvalidDecision
		}
		return nil
	}
	if guest || choice.Attempt == "" || hasKey != (choice.Action == ReplaceInstallation) {
		return errInvalidDecision
	}
	switch choice.Action {
	case ResumeInstallation, RestartInstallation, ReplaceInstallation, AbandonInstallation:
		return nil
	default:
		return errInvalidDecision
	}
}

// InterruptedInstallation carries an opaque reference to the displayed attempt.
// Callers echo it unchanged, including when switching from recovery to a key.
type InterruptedInstallation struct {
	Attempt string
	err     error
}

func (e *InterruptedInstallation) Error() string { return e.err.Error() }
func (e *InterruptedInstallation) Unwrap() error { return e.err }

const revisionSeparator = ":"

func (pending *installationRecord) attemptID() string {
	return pending.OperationID + "." + strconv.FormatUint(pending.Generation, 10)
}

func (pending *installationRecord) attempt() string {
	return pending.attemptAt(pending.RelayRevision)
}

// The profile revision fingerprints a saved key. Scope it to this claim so the
// desktop never sees a reusable fingerprint or the settings import marker.
func (pending *installationRecord) attemptAt(observed pairingRevision) string {
	id := pending.attemptID()
	tag := hmac.New(sha256.New, []byte(pending.ClaimSecret))
	tag.Write([]byte(id + "\x00" + observed.ImportID + "\x00" + observed.Profile))
	return id + revisionSeparator + encode(tag.Sum(nil))
}

func (pending *installationRecord) offer(observed pairingRevision, cause error) error {
	// A full import withdraws the original grant even for an identical profile.
	if observed.ImportID != pending.RelayRevision.ImportID {
		return cause
	}
	return &InterruptedInstallation{Attempt: pending.attemptAt(observed), err: cause}
}

func (request Request) target(saved Snapshot) (*installationRecord, error) {
	pending := saved.installationFor(request.URL)
	choice := request.Installation
	if choice.Action == "" {
		if pending != nil && (request.AccessKey != "" || request.Anonymous) && pending.RelayRevision.ImportID == saved.importID {
			return nil, pending.offer(saved.relayRevision(request.URL), ErrInstallationPending)
		}
		return pending, nil
	}

	id, _, ok := strings.Cut(choice.Attempt, revisionSeparator)
	if pending == nil || !ok || id != pending.attemptID() {
		return nil, ErrSetupSuperseded
	}
	current := saved.relayRevision(request.URL)
	switch choice.Action {
	case ReplaceInstallation:
		// A manual key is a new decision about the displayed profile, including
		// its absence after removal. Never rebase the claimed key itself.
		if current.ImportID != pending.RelayRevision.ImportID || choice.Attempt != pending.attemptAt(current) {
			return nil, pending.offer(current, ErrSettingsChanged)
		}
	case AbandonInstallation:
		// The original recovery prompt can release its claim even after removal.
		if choice.Attempt != pending.attempt() && choice.Attempt != pending.attemptAt(current) {
			return nil, ErrSettingsChanged
		}
	default:
		if current != pending.RelayRevision || choice.Attempt != pending.attempt() {
			return nil, ErrSettingsChanged
		}
	}
	return pending, nil
}
