package task

import (
	"errors"
)

var ErrInvalidSettlement = errors.New("task result violates its settlement contract")

// Settlement is the workflow's authoritative decision after resource cleanup.
// Both Wait and lifecycle observers receive this same decision; neither infers
// an outcome from a stop request or the presence of a low-level cause.
//
// Err and CleanupError stay orthogonal so secondary teardown faults never
// overwrite or corrupt primary workflow error classification:
//   - Err carries only the primary workflow error (or an optional cancellation
//     cause under OutcomeCancelled); under OutcomeFailed it is nil when only
//     teardown failed.
//   - CleanupError and CleanupClass carry teardown failure independently.
//   - FailureClass is the authoritative task failure class: the primary failure
//     class when Err != nil, or CleanupClass when Err == nil && CleanupError != nil.
type Settlement struct {
	Outcome      Outcome
	FailureClass FailureClass
	// Cancellation may retain its cause without becoming a business failure.
	// Outcome, rather than Err alone, distinguishes those terminal states.
	Err          error
	CleanupError error
	CleanupClass FailureClass
}

// PrimaryOrCleanupError returns Err when present, falling back to CleanupError
// when teardown failed without a primary business error.
func (settlement Settlement) PrimaryOrCleanupError() error {
	if settlement.Err != nil {
		return settlement.Err
	}
	return settlement.CleanupError
}

// LocalCleanupError returns CleanupError when local resource teardown failed.
// Remote network teardown failures belong to the task's own settlement rather
// than process-wide Engine.Close ownership.
func (settlement Settlement) LocalCleanupError() error {
	if settlement.CleanupError == nil || settlement.CleanupClass == FailureNetwork {
		return nil
	}
	return settlement.CleanupError
}

func (settlement Settlement) Valid() bool {
	if settlement.FailureClass > FailureSourceDrift ||
		settlement.CleanupClass > FailureSourceDrift {
		return false
	}
	if settlement.CleanupError == nil {
		if settlement.CleanupClass != FailureNone {
			return false
		}
	} else if settlement.CleanupClass == FailureNone || settlement.Outcome != OutcomeFailed {
		return false
	}
	switch settlement.Outcome {
	case OutcomeSuccess, OutcomeStopped:
		return settlement.FailureClass == FailureNone && settlement.Err == nil
	case OutcomeCancelled:
		return settlement.FailureClass == FailureNone
	case OutcomePartial, OutcomePaused:
		return settlement.FailureClass != FailureNone && settlement.Err != nil
	case OutcomeFailed:
		if settlement.FailureClass == FailureNone {
			return false
		}
		if settlement.Err != nil {
			return true
		}
		return settlement.CleanupError != nil && settlement.FailureClass == settlement.CleanupClass
	default:
		return false
	}
}

func (settlement Settlement) Checked() Settlement {
	if settlement.Valid() {
		return settlement
	}
	cleanupClass := FailureNone
	if settlement.CleanupError != nil {
		if settlement.CleanupClass > FailureNone && settlement.CleanupClass <= FailureSourceDrift {
			cleanupClass = settlement.CleanupClass
		} else {
			cleanupClass = FailureLocal
		}
	}
	return Settlement{
		Outcome:      OutcomeFailed,
		FailureClass: FailureLocal,
		Err:          errors.Join(ErrInvalidSettlement, settlement.Err),
		CleanupError: settlement.CleanupError,
		CleanupClass: cleanupClass,
	}
}
