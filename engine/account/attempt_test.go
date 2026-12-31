package account

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
)

func TestCommandAttemptDistinguishesSubmissionFromRefusal(t *testing.T) {
	config, issued := accountFixture(t)
	config.Store = &MemoryStore{record: cachedRecord(issued)}
	calls := 0
	config.Client = newAuthorityClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return accountReply(t, http.StatusBadRequest, fault{Kind: "invalid"}), nil
		case 2:
			return failAccountDial(req, &net.DNSError{})
		default:
			return nil, context.DeadlineExceeded
		}
	}))
	s := testService(t, config)
	status, _ := s.Snapshot()
	check := func(err error, op Operation, outcome RemoteOutcome, code FailureCode, requests int) {
		t.Helper()
		receipt := ResolveCommandFailure(err, status)
		if receipt.Attempt != (Attempt{Operation: op, Outcome: outcome}) || receipt.Code != code || calls != requests {
			t.Fatalf("%v: got %+v after %d requests, expected %s/%s after %d", op, receipt, calls, code, outcome, requests)
		}
		fields := diagnostics.Fields{}
		receipt.AddDiagnosticFields(fields)
		if fields["operation"].Text() != string(op) || fields["remote_outcome"].Text() != string(outcome) {
			t.Fatalf("attempt missing from diagnostics: %v", fields)
		}
		if outcome == Unconfirmed && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("command lost transport cause")
		}
	}
	check(s.SetPassword(t.Context(), status.Account, "bad name", "test-password"), CommandPassword, NotSubmitted, FailureInvalidInput, 0)
	check(s.SetPassword(t.Context(), status.Account, "alice", "test-password"), CommandPassword, Rejected, FailureInvalidInput, 1)
	check(s.RevokeCredential(t.Context(), status.Account, issued.Credential), CommandRevokeCurrent, NotSubmitted, FailureUnreachable, 2)
	check(s.SetPassword(t.Context(), status.Account, "alice", "test-password"), CommandPassword, Unconfirmed, FailureUnreachable, 3)
	check(s.RevokeCredential(t.Context(), status.Account, [16]byte{23}), CommandRevoke, Unconfirmed, FailureUnreachable, 4)
	check(s.RevokeCredential(t.Context(), status.Account, issued.Credential), CommandRevokeCurrent, Unconfirmed, FailureUnreachable, 6)
}
