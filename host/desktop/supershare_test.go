package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/supershare"
)

type redeemFunc func(context.Context, string, string) (supershare.Plan, error)

func (f redeemFunc) Redeem(ctx context.Context, code, key string) (supershare.Plan, error) {
	return f(ctx, code, key)
}

func redemptionRequest() Request {
	return Request{Command: "redeem_supershare_code", OperationID: "supershare:1",
		SuperShare: &SuperShareInput{Code: "private-redemption-code", IdempotencyKey: strings.Repeat("a", 32)}}
}

func TestRedemptionReceiptsAreIndependentOfAccountAndConnection(t *testing.T) {
	request := redemptionRequest()
	var calls atomic.Int32
	done := make(chan struct{})
	app := newApplication("session", dependencies{
		close: func(context.Context) error { return nil },
		log: func(_ string, v any) {
			payload, err := json.Marshal(v)
			if err != nil || strings.Contains(string(payload), request.SuperShare.Code) || strings.Contains(string(payload), request.SuperShare.IdempotencyKey) {
				t.Error("unsafe diagnostic payload")
			}
		},
		redemption: redeemFunc(func(ctx context.Context, code, key string) (supershare.Plan, error) {
			calls.Add(1)
			if code != request.SuperShare.Code || key != request.SuperShare.IdempotencyKey {
				t.Error("redemption payload changed")
			}
			select {
			case <-done:
				return supershare.Month, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}),
	})
	defer app.close()
	first := app.execute(request)
	if first.Error != nil || !first.Snapshot.active() || first.Snapshot.SuperShareRedemption.State != redemptionRunning {
		t.Fatal(first.Error)
	}
	replay := app.execute(request)
	if replay.Error != nil || replay.Snapshot.Revision != first.Snapshot.Revision {
		t.Fatal("replay changed running state")
	}
	conflicting := request
	conflicting.OperationID = "supershare:2"
	if app.execute(conflicting).Error == nil {
		t.Fatal("concurrent request accepted")
	}
	close(done)
	app.work.Wait()
	replay = app.execute(request)
	receipt := replay.Snapshot.SuperShareRedemption
	if calls.Load() != 1 || replay.Snapshot.active() || replay.Snapshot.Revision <= first.Snapshot.Revision ||
		receipt.OperationID != request.OperationID || receipt.State != redemptionSucceeded || receipt.Plan != supershare.Month {
		t.Fatalf("invalid receipt %+v", receipt)
	}
	if first.Snapshot.SuperShareRedemption.State != redemptionRunning {
		t.Fatal("mutated published snapshot")
	}
}

func TestRedemptionCopiesCallerInputBeforeAsyncRun(t *testing.T) {
	request := redemptionRequest()
	wantCode := request.SuperShare.Code
	wantKey := request.SuperShare.IdempotencyKey
	release := make(chan struct{})
	var gotCode, gotKey string
	app := newApplication("session", dependencies{
		close: func(context.Context) error { return nil },
		log:   func(string, any) {},
		redemption: redeemFunc(func(ctx context.Context, code, key string) (supershare.Plan, error) {
			<-release
			gotCode, gotKey = code, key
			return supershare.Month, nil
		}),
	})
	defer app.close()
	if reply := app.execute(request); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	request.SuperShare.Code = "mutated-after-submit"
	request.SuperShare.IdempotencyKey = strings.Repeat("b", 32)
	close(release)
	app.work.Wait()
	if gotCode != wantCode || gotKey != wantKey {
		t.Fatalf("got (%q, %q), want (%q, %q)", gotCode, gotKey, wantCode, wantKey)
	}
}

func TestCloseCancelsRedemption(t *testing.T) {
	started := make(chan struct{})
	app := newApplication("session", dependencies{
		close: func(context.Context) error { return nil }, log: func(string, any) {},
		redemption: redeemFunc(func(ctx context.Context, _, _ string) (supershare.Plan, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		}),
	})
	if app.execute(redemptionRequest()).Error != nil {
		t.Fatal("rejected")
	}
	<-started
	if err := app.close().Err; err != nil {
		t.Fatal(err)
	}
	if app.snapshot().SuperShareRedemption.State != redemptionUnavailable {
		t.Fatal("redemption did not settle")
	}
}

func TestRedemptionCompletionLogsSanitizedDiagnostics(t *testing.T) {
	request := redemptionRequest()
	var completed map[string]any
	captureLog := func(event string, v any) {
		payload, err := json.Marshal(v)
		if err != nil || strings.Contains(string(payload), request.SuperShare.Code) || strings.Contains(string(payload), request.SuperShare.IdempotencyKey) {
			t.Errorf("unsafe diagnostic payload for %s", event)
		}
		if event == "host.supershare_redeem_completed" {
			if err := json.Unmarshal(payload, &completed); err != nil {
				t.Fatalf("decode completed log: %v", err)
			}
		}
	}

	t.Run("structured unavailable error fields", func(t *testing.T) {
		completed = nil
		app := newApplication("session", dependencies{
			close: func(context.Context) error { return nil },
			log:   captureLog,
			redemption: redeemFunc(func(context.Context, string, string) (supershare.Plan, error) {
				return "", &supershare.UnavailableError{
					Reason:      supershare.ReasonHTTPStatus,
					HTTPStatus:  400,
					ServerError: "invalid_source_address",
					Attempts:    1,
				}
			}),
		})
		defer app.close()
		if app.execute(request).Error != nil {
			t.Fatal("rejected")
		}
		app.work.Wait()
		if app.snapshot().SuperShareRedemption.State != redemptionUnavailable {
			t.Fatalf("state=%q", app.snapshot().SuperShareRedemption.State)
		}
		if completed["state"] != string(redemptionUnavailable) ||
			completed["reason"] != string(supershare.ReasonHTTPStatus) ||
			completed["http_status"] != float64(400) ||
			completed["server_error"] != "invalid_source_address" ||
			completed["attempts"] != float64(1) {
			t.Fatalf("unexpected completed log: %+v", completed)
		}
	})

	t.Run("unconfigured redemption service", func(t *testing.T) {
		completed = nil
		app := newApplication("session", dependencies{
			close: func(context.Context) error { return nil },
			log:   captureLog,
		})
		defer app.close()
		if app.execute(request).Error != nil {
			t.Fatal("rejected")
		}
		app.work.Wait()
		if completed["state"] != string(redemptionUnavailable) || completed["reason"] != "unconfigured" {
			t.Fatalf("unexpected completed log: %+v", completed)
		}
		if _, hasStatus := completed["http_status"]; hasStatus {
			t.Fatalf("unexpected http_status: %+v", completed)
		}
	})
}

func TestRedemptionValidationAndWatermarkGuards(t *testing.T) {
	const secretCode = "WS-VALIDATION-SECRET-CODE"
	const otherCode = "WS-OTHER-CODE"
	validKey := strings.Repeat("a", 32)
	otherKey := strings.Repeat("b", 32)
	var calls atomic.Int32
	app := newApplication("session", dependencies{
		close: func(context.Context) error { return nil },
		log: func(event string, v any) {
			payload, err := json.Marshal(v)
			if err != nil || strings.Contains(string(payload), secretCode) ||
				strings.Contains(string(payload), otherCode) ||
				strings.Contains(string(payload), validKey) || strings.Contains(string(payload), otherKey) {
				t.Errorf("unsafe diagnostic payload for %s", event)
			}
		},
		redemption: redeemFunc(func(context.Context, string, string) (supershare.Plan, error) {
			calls.Add(1)
			return supershare.Month, nil
		}),
	})
	t.Cleanup(func() { _ = app.close() })

	invalidCases := []struct {
		name string
		req  Request
	}{
		{"empty operation id", Request{Command: "redeem_supershare_code", OperationID: "", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"wrong prefix", Request{Command: "redeem_supershare_code", OperationID: "other:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"missing sequence", Request{Command: "redeem_supershare_code", OperationID: "supershare:", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"zero sequence", Request{Command: "redeem_supershare_code", OperationID: "supershare:0", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"leading zero sequence", Request{Command: "redeem_supershare_code", OperationID: "supershare:01", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"signed sequence", Request{Command: "redeem_supershare_code", OperationID: "supershare:+1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"non-numeric sequence", Request{Command: "redeem_supershare_code", OperationID: "supershare:abc", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}}},
		{"nil supershare payload", Request{Command: "redeem_supershare_code", OperationID: "supershare:1"}},
		{"empty idempotency key", Request{Command: "redeem_supershare_code", OperationID: "supershare:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: ""}}},
		{"odd-length hex key", Request{Command: "redeem_supershare_code", OperationID: "supershare:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: strings.Repeat("a", 31)}}},
		{"oversized hex key", Request{Command: "redeem_supershare_code", OperationID: "supershare:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: strings.Repeat("a", 34)}}},
		{"non-hex 32-char key", Request{Command: "redeem_supershare_code", OperationID: "supershare:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: strings.Repeat("g", 32)}}},
	}
	for _, tc := range invalidCases {
		reply := app.execute(tc.req)
		if reply.Error == nil || reply.Error.Code != "request_rejected" {
			t.Fatalf("%s: reply = %+v, want request_rejected", tc.name, reply)
		}
	}
	if calls.Load() != 0 || app.snapshot().SuperShareRedemption != nil {
		t.Fatalf("invalid requests mutated state: calls=%d receipt=%+v", calls.Load(), app.snapshot().SuperShareRedemption)
	}

	// Accept supershare:2 so watermark guards can test equal-seq digest mismatches and lower-seq regressions.
	accepted := Request{
		Command:     "redeem_supershare_code",
		OperationID: "supershare:2",
		SuperShare:  &SuperShareInput{Code: secretCode, IdempotencyKey: validKey},
	}
	if reply := app.execute(accepted); reply.Error != nil {
		t.Fatalf("accepted request rejected: %+v", reply.Error)
	}
	app.work.Wait()

	conflictCases := []struct {
		name string
		req  Request
	}{
		{
			"same sequence with different code",
			Request{Command: "redeem_supershare_code", OperationID: "supershare:2", SuperShare: &SuperShareInput{Code: otherCode, IdempotencyKey: validKey}},
		},
		{
			"same sequence with different key",
			Request{Command: "redeem_supershare_code", OperationID: "supershare:2", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: otherKey}},
		},
		{
			"stale lower sequence",
			Request{Command: "redeem_supershare_code", OperationID: "supershare:1", SuperShare: &SuperShareInput{Code: secretCode, IdempotencyKey: validKey}},
		},
	}
	for _, tc := range conflictCases {
		reply := app.execute(tc.req)
		if reply.Error == nil || reply.Error.Code != "request_rejected" {
			t.Fatalf("%s: reply = %+v, want request_rejected", tc.name, reply)
		}
	}
	replay := app.execute(accepted)
	if replay.Error != nil || replay.Snapshot == nil || replay.Snapshot.SuperShareRedemption == nil ||
		replay.Snapshot.SuperShareRedemption.OperationID != "supershare:2" ||
		replay.Snapshot.SuperShareRedemption.State != redemptionSucceeded ||
		replay.Snapshot.SuperShareRedemption.Plan != supershare.Month {
		t.Fatalf("exact replay after conflicts = %+v", replay)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}

	if err := app.close().Err; err != nil {
		t.Fatal(err)
	}
	closedReply := app.execute(Request{
		Command:     "redeem_supershare_code",
		OperationID: "supershare:3",
		SuperShare:  &SuperShareInput{Code: secretCode, IdempotencyKey: validKey},
	})
	if closedReply.Error == nil || !strings.Contains(closedReply.Error.Message, engine.ErrClosed.Error()) || calls.Load() != 1 {
		t.Fatalf("closed reply = %+v (calls=%d)", closedReply, calls.Load())
	}
}

func TestRedemptionSequentialOperationsAndOutcomes(t *testing.T) {
	type outcomeStep struct {
		opID           string
		code           string
		key            string
		plan           supershare.Plan
		err            error
		wantState      RedemptionState
		wantPlan       supershare.Plan
		wantRetryAfter uint32
		wantReason     string
		wantExactJSON  string
	}
	steps := []outcomeStep{
		{
			opID: "supershare:1", code: "WS-STEP-1", key: strings.Repeat("1", 32),
			err: supershare.ErrInvalidCode, wantState: redemptionInvalid,
		},
		{
			opID: "supershare:2", code: "WS-STEP-2", key: strings.Repeat("2", 32),
			err: &supershare.RateLimited{RetryAfterSeconds: 45}, wantState: redemptionLimited, wantRetryAfter: 45,
		},
		{
			opID: "supershare:3", code: "WS-STEP-3", key: strings.Repeat("3", 32),
			err: &supershare.RateLimited{RetryAfterSeconds: 0}, wantState: redemptionLimited, wantRetryAfter: 0,
			// Pairs with Rust RedemptionStatus::RateLimited #[serde(default)] when Go omits zero RetryAfterSeconds.
			wantExactJSON: `{"operation_id":"supershare:3","state":"rate_limited"}`,
		},
		{
			opID: "supershare:4", code: "WS-STEP-4", key: strings.Repeat("4", 32),
			plan: supershare.Plan("unexpected"), wantState: redemptionUnavailable, wantReason: string(supershare.ReasonInvalidPlan),
		},
		{
			opID: "supershare:5", code: "WS-STEP-5", key: strings.Repeat("5", 32),
			err: context.DeadlineExceeded, wantState: redemptionUnavailable, wantReason: string(supershare.ReasonTimeout),
		},
		{
			opID: "supershare:6", code: "WS-STEP-6", key: strings.Repeat("6", 32),
			err: errors.New("unexpected upstream fault"), wantState: redemptionUnavailable, wantReason: "unknown",
		},
		{
			opID: "supershare:7", code: "WS-STEP-7", key: strings.Repeat("7", 32),
			plan: supershare.LongTerm, wantState: redemptionSucceeded, wantPlan: supershare.LongTerm,
		},
	}

	var stepIndex atomic.Int32
	var completed map[string]any
	app := newApplication("session", dependencies{
		close: func(context.Context) error { return nil },
		log: func(event string, v any) {
			payload, err := json.Marshal(v)
			if err != nil {
				t.Errorf("marshal %s: %v", event, err)
				return
			}
			for _, step := range steps {
				if strings.Contains(string(payload), step.code) || strings.Contains(string(payload), step.key) {
					t.Errorf("unsafe diagnostic payload for %s", event)
				}
			}
			if event == "host.supershare_redeem_completed" {
				if err := json.Unmarshal(payload, &completed); err != nil {
					t.Errorf("decode completed log: %v", err)
				}
			}
		},
		redemption: redeemFunc(func(_ context.Context, code, key string) (supershare.Plan, error) {
			step := steps[stepIndex.Add(1)-1]
			if code != step.code || key != step.key {
				t.Errorf("%s: got (%q, %q), want (%q, %q)", step.opID, code, key, step.code, step.key)
			}
			return step.plan, step.err
		}),
	})
	defer app.close()

	var previousRevision uint64
	for i, step := range steps {
		completed = nil
		req := Request{
			Command:     "redeem_supershare_code",
			OperationID: step.opID,
			SuperShare:  &SuperShareInput{Code: step.code, IdempotencyKey: step.key},
		}
		startReply := app.execute(req)
		if startReply.Error != nil || startReply.Snapshot == nil || startReply.Snapshot.Revision <= previousRevision ||
			startReply.Snapshot.SuperShareRedemption == nil ||
			startReply.Snapshot.SuperShareRedemption.OperationID != step.opID ||
			startReply.Snapshot.SuperShareRedemption.State != redemptionRunning {
			t.Fatalf("%s start reply = %+v", step.opID, startReply)
		}
		app.work.Wait()

		settled := app.snapshot()
		receipt := settled.SuperShareRedemption
		if settled.Revision <= startReply.Snapshot.Revision || receipt == nil ||
			receipt.OperationID != step.opID || receipt.State != step.wantState ||
			receipt.Plan != step.wantPlan || receipt.RetryAfterSeconds != step.wantRetryAfter {
			t.Fatalf("%s settled receipt = %+v (rev %d <= %d)", step.opID, receipt, settled.Revision, startReply.Snapshot.Revision)
		}
		previousRevision = settled.Revision

		if step.wantReason != "" && completed["reason"] != step.wantReason {
			t.Fatalf("%s completed reason = %v, want %q (log=%+v)", step.opID, completed["reason"], step.wantReason, completed)
		}
		if step.wantExactJSON != "" {
			wire, err := json.Marshal(receipt)
			if err != nil || string(wire) != step.wantExactJSON {
				t.Fatalf("%s wire JSON = %s (err=%v), want %s", step.opID, wire, err, step.wantExactJSON)
			}
		}
		if i > 0 {
			stale := Request{
				Command:     "redeem_supershare_code",
				OperationID: steps[i-1].opID,
				SuperShare:  &SuperShareInput{Code: steps[i-1].code, IdempotencyKey: steps[i-1].key},
			}
			if reply := app.execute(stale); reply.Error == nil {
				t.Fatalf("%s: stale replay of %s was accepted", step.opID, stale.OperationID)
			}
		}
	}
	if int(stepIndex.Load()) != len(steps) {
		t.Fatalf("calls=%d, want %d", stepIndex.Load(), len(steps))
	}
}
