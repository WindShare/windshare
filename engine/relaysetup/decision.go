package relaysetup

import "errors"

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

func (request Request) target(saved Snapshot) (*installationRecord, error) {
	pending := saved.installationFor(request.URL)
	if request.Installation.Action != "" {
		if pending == nil || pending.attempt() != request.Installation.Attempt {
			return nil, ErrSetupSuperseded
		}
		// An explicit cancellation can still release a stale installation.
		if request.Installation.Action != AbandonInstallation && saved.relayRevision(request.URL) != pending.RelayRevision {
			return nil, ErrSettingsChanged
		}
	} else if pending != nil && (request.AccessKey != "" || request.Anonymous) {
		// A successful full import already withdrew the old authorization.
		// An ordinary key or guest request cannot retire an otherwise live grant.
		if pending.RelayRevision.ImportID == saved.importID {
			return nil, &InterruptedInstallation{Attempt: pending.attempt(), err: ErrInstallationPending}
		}
	}
	return pending, nil
}
