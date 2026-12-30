package relaysetup

import (
	"errors"
	"strings"

	"github.com/windshare/windshare/engine/internal/relaymount"
)

const (
	pairingPrefix    = "pair-"
	revocationPrefix = "revoke-"
)

var errAmbiguousTarget = errors.New("multiple relay records match this address. Use the reference from relay setup")

// CancelTarget preserves the displayed generation and settings decision even
// if a different process resumes or replaces the pairing before the next run.
func (offer InstallationOffer) CancelTarget() string {
	return pairingPrefix + offer.Attempt
}

// PendingRevocation keeps a failed discard tied to its durable receipt.
// A later profile edit or installation cannot change who issued the grant.
type PendingRevocation struct {
	RetryTarget string
	err         error
}

func (e *PendingRevocation) Error() string { return e.err.Error() }
func (e *PendingRevocation) Unwrap() error { return e.err }

func (work revocation) retryError(err error) error {
	if err == nil {
		return nil
	}
	return &PendingRevocation{RetryTarget: revocationPrefix + work.OperationID, err: err}
}

func (authority claimAuthority) validInputURL() bool {
	if _, err := discoveryBaseURL(authority.InputURL); err != nil {
		return false
	}
	input := relaymount.Inspect(authority.InputURL)
	return input.Ambiguous() && !authority.unverifiedMount() && sameRelay(input.Current, authority.RelayURL)
}

// A raw spelling may name a different historical receipt. Never infer an
// alias from the current dialer just because that receipt has disappeared.
func (authority claimAuthority) matchesCancellation(key string) bool {
	return receiptKey(authority.RelayURL) == key || authority.InputURL != "" && authority.InputURL == key
}

func (service *Service) cancellationTarget(target string) (*installationRecord, error) {
	if attempt, ok := strings.CutPrefix(target, pairingPrefix); ok {
		saved, err := service.loadRecords()
		if err != nil {
			return nil, err
		}
		id, _, _ := strings.Cut(attempt, ".")
		pending := saved.installations[id]
		if !pending.isAttempt(attempt) {
			return nil, ErrSetupSuperseded
		}
		offer := pending.options(saved.relayRevision(pending.RelayURL))
		if err := pending.checkAbandon(attempt, offer); err != nil {
			return nil, err
		}
		return pending, nil
	}
	saved, err := service.records(target)
	if err != nil {
		return nil, err
	}
	key := receiptKey(target)
	var match *installationRecord
	for _, pending := range saved.installations {
		if !pending.matchesCancellation(key) {
			continue
		}
		if match != nil {
			service.dependencies.Log.Warn("relay_cancel_ambiguous", "operation_id", pending.OperationID, "other_operation_id", match.OperationID)
			return nil, errAmbiguousTarget
		}
		match = pending
	}
	if match != nil {
		return match, nil
	}
	if len(saved.invalidRecords) != 0 {
		return nil, ErrDamagedRecord
	}
	return nil, ErrNoPendingSetup
}

func (service *Service) cleanupTargets(target string) (Snapshot, []revocation, error) {
	if id, ok := strings.CutPrefix(target, revocationPrefix); ok {
		if !validOperationID(id) {
			return Snapshot{}, nil, errInvalidDecision
		}
		saved, err := service.loadRecords()
		if err != nil {
			return Snapshot{}, nil, err
		}
		if work, found := saved.revocations[id]; found {
			return saved, []revocation{work}, nil
		}
		service.dependencies.Log.Debug("relay_revocation_skipped", "operation_id", id, "reason", "receipt_missing")
		return saved, nil, nil
	}
	saved, err := service.records(target)
	if err != nil {
		return Snapshot{}, nil, err
	}
	key := receiptKey(target)
	var matches []revocation
	for _, work := range saved.revocations {
		if !work.matchesCancellation(key) {
			continue
		}
		// An explicit URL audit can batch grants for one recovery row.
		if len(matches) > 0 && receiptKey(matches[0].RelayURL) != receiptKey(work.RelayURL) {
			service.dependencies.Log.Warn("relay_cleanup_ambiguous", "operation_id", work.OperationID, "other_operation_id", matches[0].OperationID)
			return Snapshot{}, nil, errAmbiguousTarget
		}
		matches = append(matches, work)
	}
	return saved, matches, nil
}
