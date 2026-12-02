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

type redemptionService interface {
	Redeem(context.Context, string, string) (supershare.Plan, error)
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
	a.work.Go(func() {
		result := a.runRedemption(request.OperationID, in)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.redemption.view = &result
		a.deps.log("host.supershare_redeem_completed", map[string]any{
			"operation_id": result.OperationID, "state": result.State,
			"plan": result.Plan, "retry_after_seconds": result.RetryAfterSeconds,
		})
		a.snapshotLocked()
	})
	return nil
}

func (a *Application) runRedemption(id string, input *SuperShareInput) SuperShareRedemption {
	result := SuperShareRedemption{OperationID: id, State: redemptionUnavailable}
	if a.deps.redemption == nil {
		return result
	}
	plan, err := a.deps.redemption.Redeem(a.lifetime, input.Code, input.IdempotencyKey)
	limited, isLimited := errors.AsType[*supershare.RateLimited](err)
	switch {
	case err == nil && (plan == supershare.Month || plan == supershare.LongTerm):
		result.State, result.Plan = redemptionSucceeded, plan
	case errors.Is(err, supershare.ErrInvalidCode):
		result.State = redemptionInvalid
	case isLimited:
		result.State, result.RetryAfterSeconds = redemptionLimited, limited.RetryAfterSeconds
	}
	return result
}
