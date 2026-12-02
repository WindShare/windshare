package desktop

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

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
	if err := app.close(); err != nil {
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
