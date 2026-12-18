package receive_test

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/internal/receive"
)

func TestReceiverRecoveryContract(t *testing.T) {
	data, err := os.ReadFile("../../../core/testvectors/receiver-recovery.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name          string
		Original      *receive.CheckpointFixture
		Current       receive.AttemptFixture
		Decision      string
		RefusalReason string
		Progress      string
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("empty receiver recovery contract")
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			completed, discards := receive.SettleRecoveryReports(t, c.Original, c.Current)
			outcome := completed.Value.Recovery
			decision := "refused"
			if outcome.ShareStopped() {
				decision = "ended"
			} else if errors.Is(completed.Err, relayset.ErrReceiverUnavailable) {
				decision = "retry"
			} else if _, ok := errors.AsType[*relayset.ReceiverJoinFailure](completed.Err); !ok {
				t.Fatalf("unexpected recovery failure: %v", completed.Err)
			}
			if decision != c.Decision {
				t.Fatalf("decision=%s want=%s cause=%v", decision, c.Decision, completed.Err)
			}
			if c.RefusalReason != "" {
				checkRefusalReason(t, completed.Err, c.RefusalReason)
			}
			switch c.Progress {
			case "retain":
				if outcome.Retention != receive.RetentionCheckpoints || discards != 0 {
					t.Fatalf("expected retained progress: recovery=%+v discards=%d", outcome, discards)
				}
			case "discard":
				if outcome.Retention != receive.RetentionDiscarded || discards != 1 {
					t.Fatalf("expected discarded progress: recovery=%+v discards=%d", outcome, discards)
				}
			default:
				t.Fatalf("unknown progress expectation %q", c.Progress)
			}
		})
	}
}

func checkRefusalReason(t *testing.T, err error, reason string) {
	t.Helper()
	want, known := map[string]engine.FailureCode{
		"access-denied": engine.FailureRelayAccessDenied,
		"rejected":      engine.FailureRelayRejected,
	}[reason]
	if !known {
		t.Fatalf("unknown refusal reason %q", reason)
	}
	if failure, ok := engine.DescribeFailure(err); !ok || failure.Code != want {
		t.Fatalf("failure=%s want=%s cause=%v", failure.Code, want, err)
	}
}
