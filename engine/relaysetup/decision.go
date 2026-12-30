package relaysetup

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"strconv"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/relayconfig"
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

// A removed profile can be replaced by a new manual key, but must never
// be recreated by confirming the original claim. A full import goes further
// and withdraws even that replacement offer.
type InstallationOptions string

const (
	CanResume       InstallationOptions = "resume"
	CanReplace      InstallationOptions = "replace"
	CanOnlyAbandon  InstallationOptions = "abandon"
	UnverifiedMount InstallationOptions = "unverified_mount"
)

type InstallationOffer struct {
	Attempt string              `json:"attempt"`
	Options InstallationOptions `json:"options"`
}

func (pending *installationRecord) disposition(observed PairingRevision) InstallationOptions {
	switch {
	case pending.unverifiedMount():
		return UnverifiedMount
	case pending.RelayRevision.ImportID != observed.ImportID:
		return CanOnlyAbandon
	case pending.RelayRevision != observed:
		return CanReplace
	default:
		return CanResume
	}
}

func (pending *installationRecord) options(observed PairingRevision) InstallationOffer {
	options := pending.disposition(observed)
	if options == UnverifiedMount {
		// Discard belongs to this claim, independent of edits at either possible target.
		observed = pending.RelayRevision
	}
	return InstallationOffer{Attempt: pending.attemptAt(observed), Options: options}
}

type InterruptedInstallation struct {
	InstallationOffer
	err error
}

func (e *InterruptedInstallation) Error() string {
	if errors.Is(e.err, ErrSettingsChanged) || errors.Is(e.err, ErrInstallationPending) {
		switch e.Options {
		case CanReplace:
			return "relay settings changed. This installation can no longer be resumed"
		case CanOnlyAbandon:
			return "imported settings invalidated this pairing"
		case UnverifiedMount:
			return "the original relay address cannot be verified. Discard this pairing and authorize the relay again"
		}
	}
	return e.err.Error()
}

func (e *InterruptedInstallation) Unwrap() error { return e.err }

// UncommittedAttempt scopes a late discard to the installation this request
// was saving. Before a resume acquires its next generation, the user can
// still abandon the displayed attempt. A replacement prompt never owns it.
func (result Result) UncommittedAttempt(choice InstallationDecision, err error) string {
	if err == nil || errors.Is(err, relayconfig.ErrCommitUnknown) || errors.Is(err, ErrSetupSuperseded) {
		return ""
	}
	if result.activationAttempt != "" {
		if _, interrupted := errors.AsType[*InterruptedInstallation](err); interrupted {
			return result.activationAttempt
		}
		// Activation already settled its own retirement, including any failure.
		return ""
	}
	if choice.Action == ResumeInstallation {
		return choice.Attempt
	}
	return ""
}

const revisionSeparator = ":"

func (pending *installationRecord) attemptID() string {
	return pending.OperationID + "." + strconv.FormatUint(pending.Generation, 10)
}

func (pending *installationRecord) isAttempt(attempt string) bool {
	id, _, ok := strings.Cut(attempt, revisionSeparator)
	return pending != nil && ok && id == pending.attemptID()
}

func (pending *installationRecord) attempt() string {
	return pending.attemptAt(pending.RelayRevision)
}

// The profile revision fingerprints a saved key. Scope it to this claim so the
// desktop never sees a reusable fingerprint or the settings import marker.
func (pending *installationRecord) attemptAt(observed PairingRevision) string {
	id := pending.attemptID()
	tag := hmac.New(sha256.New, []byte(pending.ClaimSecret))
	tag.Write([]byte(id + "\x00" + observed.ImportID + "\x00" + observed.Profile))
	return id + revisionSeparator + encode(tag.Sum(nil))
}

func (offer InstallationOffer) interrupted(cause error) error {
	return &InterruptedInstallation{InstallationOffer: offer, err: cause}
}

// A full import withdraws any prior consent to replace this claim. A new
// manual key can be submitted independently against the imported settings.
func (offer InstallationOffer) replacementError(cause error) error {
	if offer.Options == CanOnlyAbandon {
		return cause
	}
	return offer.interrupted(cause)
}

func (offer InstallationOffer) checkResume(choice InstallationDecision) error {
	// Repeating an address-only add selects the current claim. A displayed
	// action must also match the revision that the user saw.
	if offer.Options != CanResume || (choice.Action != "" && choice.Attempt != offer.Attempt) {
		return offer.interrupted(ErrSettingsChanged)
	}
	return nil
}

func (pending *installationRecord) checkAbandon(attempt string, offer InstallationOffer) error {
	// The original recovery prompt can release its claim even after removal.
	if attempt != pending.attempt() && attempt != offer.Attempt {
		return ErrSettingsChanged
	}
	return nil
}

// Discovery may advertise an equivalent spelling that also names an unrelated
// historical receipt. Only the original request can select a prior claim.
type setupPlan struct {
	mount    string
	revision PairingRevision
	prior    *installationRecord
}

func (request Request) plan(saved Snapshot) (setupPlan, error) {
	plan := setupPlan{
		mount:    relaymount.Explicit(request.URL),
		revision: saved.relayRevision(request.URL),
		prior:    saved.installationFor(request.URL),
	}
	pending := plan.prior
	choice := request.Installation
	if choice.Action != "" {
		if !pending.isAttempt(choice.Attempt) {
			return setupPlan{}, ErrSetupSuperseded
		}
	} else if pending == nil {
		return plan, nil
	}

	offer := pending.options(plan.revision)
	if offer.Options == UnverifiedMount && choice.Action != AbandonInstallation {
		return setupPlan{}, offer.interrupted(ErrSettingsChanged)
	}
	if choice.Action == "" && (request.AccessKey != "" || request.Anonymous) {
		if offer.Options == CanOnlyAbandon {
			// A full import invalidated this claim. Retire it only if the
			// independently supplied credential or guest profile commits.
			return plan, nil
		}
		return setupPlan{}, offer.interrupted(ErrInstallationPending)
	}
	switch choice.Action {
	case ReplaceInstallation:
		// A manual key is a new decision about the displayed profile, including
		// its absence after removal. Never rebase the claimed key itself.
		if offer.Options == CanOnlyAbandon || choice.Attempt != offer.Attempt {
			return setupPlan{}, offer.replacementError(ErrSettingsChanged)
		}
	case AbandonInstallation:
		if err := pending.checkAbandon(choice.Attempt, offer); err != nil {
			return setupPlan{}, err
		}
	default:
		if err := offer.checkResume(choice); err != nil {
			return setupPlan{}, err
		}
	}
	return plan, nil
}
