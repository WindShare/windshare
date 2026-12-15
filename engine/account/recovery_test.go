package account

import (
	"errors"
	"testing"
	"time"
)

func TestRecoverySeparatesTheCommandFromBackgroundRenewal(t *testing.T) {
	failure := Failure{Code: FailureRateLimited}
	for _, test := range []struct {
		name     string
		active   bool
		deadline time.Time
		want     RecoveryAction
	}{
		{"scheduled", true, time.Unix(100, 0), WaitForRetry},
		{"inactive", false, time.Unix(100, 0), RetryLater},
		{"no deadline", true, time.Time{}, RetryLater},
	} {
		status := Snapshot{State: Unavailable, Active: test.active, RetryAt: test.deadline, Failure: failure}
		status.Recovery = status.recovery(issuanceNone)
		if status.Recovery != test.want {
			t.Errorf("%s: recovery=%q", test.name, status.Recovery)
		}
		receipt := CommandFailure{Failure: failure, Attempt: Attempt{Operation: CommandRefresh, Outcome: Rejected}}
		if got := commandRecovery(receipt, status); got != test.want {
			t.Errorf("%s: refresh recovery=%q", test.name, got)
		}
		receipt.Attempt.Operation = CommandPassword
		if got := commandRecovery(receipt, status); got != RetryLater {
			t.Errorf("%s: password recovery=%q", test.name, got)
		}
	}
}

func TestCommandAdviceBelongsToTheOriginalCredential(t *testing.T) {
	config, issued := accountFixture(t)
	original := cachedRecord(issued)
	config.Store = &MemoryStore{record: original}
	current, _ := testService(t, config).Snapshot()
	denial := &fault{Kind: "denied", Reason: denialCredentialRevoked}
	err := CommandPassword.bindFailure(original, Confirmed.failure(denial))
	if !errors.Is(err, denial) {
		t.Fatal("lost the underlying refusal")
	}
	for _, replacement := range []Snapshot{
		{Account: "another", Credential: "other", Username: "alice"},
		{Account: current.Account, Credential: "replacement"},
	} {
		receipt := ResolveCommandFailure(err, replacement)
		if receipt.Attempt != (Attempt{Operation: CommandPassword, Outcome: Confirmed}) || receipt.Code != FailureCredentialRevoked || !receipt.SelectionChanged || receipt.Recovery != CheckAccount {
			t.Fatalf("applied an old credential failure to the new selection: %+v", receipt)
		}
	}
}

func TestCommandRecoveryPriority(t *testing.T) {
	for _, test := range []struct {
		code      FailureCode
		operation Operation
		outcome   RemoteOutcome
		want      RecoveryAction
	}{
		{FailureCredentialRevoked, CommandPassword, Confirmed, UseNewPassword},
		{FailureInvalidDeviceCredential, CommandPassword, Confirmed, UseNewPassword},
		{FailureStorage, CommandPassword, Confirmed, ""},
		{FailureCredentialRevoked, CommandPassword, Rejected, SignInIfConfigured},
		{FailureAccountBlocked, CommandPassword, Confirmed, ""},
		{FailureInvalidLogin, CommandLogin, Rejected, ""},
		{FailureEmailCodeIncorrect, CommandVerify, Rejected, EnterEmailCode},
		{FailureEmailCodeRejected, CommandVerify, Rejected, RequestEmailCode},
		{FailureRateLimited, CommandNickname, Confirmed, ""},
		{FailureTimeout, CommandNickname, Unconfirmed, CheckChange},
		{FailureStorage, CommandRevoke, Confirmed, ""},
		{FailureSetupExpired, CommandRegister, NotSubmitted, RestartRegistration},
		{FailureUnreachable, CommandPassword, Unconfirmed, UseNewPassword},
		{FailureUnreachable, CommandRevokeCurrent, Unconfirmed, CheckDevice},
		{FailureUnreachable, CommandRevoke, Unconfirmed, RetryRevocation},
		{FailureUnreachable, CommandVerify, Unconfirmed, CheckRegistration},
		{FailureUnreachable, CommandResume, Unconfirmed, CheckRegistration},
		{FailureUnreachable, CommandResume, NotSubmitted, CheckRegistration},
		{FailureUnreachable, CommandEmail, Unconfirmed, CheckDelivery},
		{FailureUnreachable, CommandRegister, Unconfirmed, CheckRegistration},
	} {
		receipt := CommandFailure{Failure: Failure{Code: test.code}, Attempt: Attempt{Operation: test.operation, Outcome: test.outcome}}
		current := Snapshot{}
		switch test.operation {
		case CommandVerify:
			current.EmailCodePending = test.code == FailureEmailCodeIncorrect
		case CommandNickname:
			current.ProfileReview.Nickname = test.outcome == Unconfirmed
		}
		if got := commandRecovery(receipt, current); got != test.want {
			t.Errorf("%+v: recovery=%q, want %q", receipt, got, test.want)
		}
	}
}
