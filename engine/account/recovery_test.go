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
		status.Recovery = status.recovery(false)
		if status.Recovery != test.want {
			t.Errorf("%s: recovery=%q", test.name, status.Recovery)
		}
		receipt := CommandFailure{Failure: failure}
		if got := commandRecovery(commandRefresh, receipt, status); got != test.want {
			t.Errorf("%s: refresh recovery=%q", test.name, got)
		}
		if got := commandRecovery(commandPassword, receipt, status); got != RetryLater {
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
	err := commandPassword.bindFailure(original, afterConfirmation(PasswordChanged, denial))
	if !errors.Is(err, denial) {
		t.Fatal("lost the underlying refusal")
	}
	for _, replacement := range []Snapshot{
		{Account: "another", Credential: "other", Username: "alice"},
		{Account: current.Account, Credential: "replacement"},
	} {
		receipt := ResolveCommandFailure(err, replacement)
		if receipt.Change != PasswordChanged || receipt.Code != FailureCredentialRevoked || !receipt.SelectionChanged || receipt.Recovery != CheckAccount {
			t.Fatalf("applied an old credential failure to the new selection: %+v", receipt)
		}
	}
}

func TestCommandRecoveryPriority(t *testing.T) {
	for _, test := range []struct {
		code   FailureCode
		change ChangeOutcome
		want   RecoveryAction
	}{
		{FailureCredentialRevoked, PasswordChanged, UseNewPassword},
		{FailureAccountBlocked, PasswordChanged, ""},
		{FailureInvalidLogin, "", ""},
		{FailureEmailCodeIncorrect, "", EnterEmailCode},
		{FailureEmailCodeRejected, "", RequestEmailCode},
		{FailureRateLimited, NicknameChanged, ""},
		{FailureTimeout, ChangeUnconfirmed, CheckChange},
		{FailureStorage, CredentialRevoked, ""},
		{FailureSetupExpired, "", RestartRegistration},
	} {
		receipt := CommandFailure{Failure: Failure{Code: test.code}, Change: test.change}
		if got := commandRecovery(commandNickname, receipt, Snapshot{}); got != test.want {
			t.Errorf("%s/%s: recovery=%q, want %q", test.code, test.change, got, test.want)
		}
	}
}
