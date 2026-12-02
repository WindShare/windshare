package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/supershare"
)

// RedemptionService redeems SuperShare codes for the desktop host.
type RedemptionService interface {
	Redeem(ctx context.Context, code, idempotencyKey string) (supershare.Plan, error)
}

type SuperShareInput struct {
	Code           string `json:"code"`
	IdempotencyKey string `json:"idempotency_key"`
}

type RedemptionState string

const (
	redemptionRunning     RedemptionState = "running"
	redemptionSucceeded   RedemptionState = "succeeded"
	redemptionInvalid     RedemptionState = "invalid"
	redemptionLimited     RedemptionState = "rate_limited"
	redemptionUnavailable RedemptionState = "unavailable"
)

type SuperShareRedemption struct {
	OperationID       string          `json:"operation_id"`
	State             RedemptionState `json:"state"`
	Plan              supershare.Plan `json:"plan,omitempty"`
	RetryAfterSeconds uint32          `json:"retry_after_seconds,omitempty"`
}

type redemptionReceipt struct {
	sequence uint64
	digest   [32]byte
	view     *SuperShareRedemption
}

func (a *Application) redeemSuperShare(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	in := request.SuperShare
	const prefix = "supershare:"
	seq, err := strconv.ParseUint(strings.TrimPrefix(request.OperationID, prefix), 10, 64)
	if err != nil || seq == 0 || request.OperationID != prefix+strconv.FormatUint(seq, 10) || in == nil {
		return errors.New("invalid SuperShare request")
	}
	const keyBytes = 16
	if key, err := hex.DecodeString(in.IdempotencyKey); err != nil || len(key) != keyBytes {
		return errors.New("invalid SuperShare idempotency key")
	}
	digest := sha256.Sum256([]byte(in.IdempotencyKey + in.Code))
	previous := a.redemption
	if seq == previous.sequence && digest == previous.digest {
		return nil
	}
	if seq <= previous.sequence || (previous.view != nil && previous.view.State == redemptionRunning) {
		return errors.New("stale or conflicting SuperShare operation")
	}
	// One in-flight redemption and a monotonic watermark bound the replay state
	// without retaining codes or a growing history for the rest of the session.
	a.redemption = redemptionReceipt{
		sequence: seq, digest: digest,
		view: &SuperShareRedemption{OperationID: request.OperationID, State: redemptionRunning},
	}
	input := *in
	a.work.Go(func() {
		outcome := a.runRedemption(request.OperationID, input)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.redemption.view = &outcome.view
		fields := map[string]any{
			"operation_id":        outcome.view.OperationID,
			"state":               outcome.view.State,
			"plan":                outcome.view.Plan,
			"retry_after_seconds": outcome.view.RetryAfterSeconds,
		}
		if outcome.reason != "" {
			fields["reason"] = outcome.reason
		}
		if outcome.httpStatus != 0 {
			fields["http_status"] = outcome.httpStatus
		}
		if outcome.serverError != "" {
			fields["server_error"] = outcome.serverError
		}
		if outcome.attempts != 0 {
			fields["attempts"] = outcome.attempts
		}
		a.deps.log("host.supershare_redeem_completed", fields)
		a.snapshotLocked()
	})
	return nil
}

type redemptionOutcome struct {
	view        SuperShareRedemption
	reason      string
	httpStatus  int
	serverError string
	attempts    int
}

func (a *Application) runRedemption(id string, input SuperShareInput) redemptionOutcome {
	outcome := redemptionOutcome{
		view: SuperShareRedemption{OperationID: id, State: redemptionUnavailable},
	}
	if a.deps.redemption == nil {
		outcome.reason = "unconfigured"
		return outcome
	}
	plan, err := a.deps.redemption.Redeem(a.lifetime, input.Code, input.IdempotencyKey)
	limited, isLimited := errors.AsType[*supershare.RateLimited](err)
	switch {
	case err == nil && (plan == supershare.Month || plan == supershare.LongTerm):
		outcome.view.State, outcome.view.Plan = redemptionSucceeded, plan
	case errors.Is(err, supershare.ErrInvalidCode):
		outcome.view.State = redemptionInvalid
	case isLimited:
		outcome.view.State, outcome.view.RetryAfterSeconds = redemptionLimited, limited.RetryAfterSeconds
	default:
		outcome.reason, outcome.httpStatus, outcome.serverError, outcome.attempts = classifyUnavailable(err)
	}
	return outcome
}

func classifyUnavailable(err error) (reason string, httpStatus int, serverError string, attempts int) {
	if unavailable, ok := errors.AsType[*supershare.UnavailableError](err); ok {
		reason = string(unavailable.Reason)
		if reason == "" {
			reason = "unknown"
		}
		return reason, unavailable.HTTPStatus, unavailable.ServerError, unavailable.Attempts
	}
	switch {
	case err == nil:
		return string(supershare.ReasonInvalidPlan), 0, "", 0
	case errors.Is(err, context.Canceled):
		return string(supershare.ReasonCanceled), 0, "", 0
	case errors.Is(err, context.DeadlineExceeded):
		return string(supershare.ReasonTimeout), 0, "", 0
	default:
		return "unknown", 0, "", 0
	}
}
