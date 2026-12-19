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
		status.Recovery = status.recovery(issuancePendingVerification, "")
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
		{Selection: Selected, Account: "another", Credential: "other", Username: "alice"},
		{Selection: Selected, Account: current.Account, Credential: "replacement"},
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
		receipt := CommandFailure{Code: test.code, Attempt: Attempt{Operation: test.operation, Outcome: test.outcome}}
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

func TestFeedbackFollowsOnlyTheOriginalDelivery(t *testing.T) {
	for _, op := range []Operation{CommandEmail, CommandRequestProfileEmail} {
		t.Run(string(op), func(t *testing.T) {
			active := Snapshot{State: EmailRequired, Recovery: EnterEmailCode, registrationCodeID: "first"}
			expired := Snapshot{State: EmailRequired, Recovery: RequestEmailCode}
			replacement := active
			replacement.registrationCodeID = "second"
			if op == CommandRequestProfileEmail {
				expired = Snapshot{State: Ready, Account: "alice", Credential: "device"}
				active, replacement = expired, expired
				active.PendingEmail.Challenge.ID = "first"
				replacement.PendingEmail.Challenge.ID = "second"
			}
			active.delivery = Challenge{Mode: emailChallenge, ID: "first", DeliveryRevision: 1}.DeliveryKey(0)
			expired.delivery = active.delivery
			replacement.delivery = Challenge{Mode: emailChallenge, ID: "second", DeliveryRevision: 2}.DeliveryKey(0)
			replacement.deliverySource = storedDelivery
			for _, tc := range []struct {
				source deliverySource
				advice RecoveryAction
			}{{storedDelivery, EnterEmailCode}, {sessionDelivery, UseSessionCode}} {
				active.deliverySource, expired.deliverySource = tc.source, tc.source
				sent := CommandFailure{owner: commandOwner{delivery: active.delivery}, Attempt: Attempt{Operation: op, Outcome: Confirmed}, Recovery: tc.advice}
				if got := sent.FollowUp(active); got != sent {
					t.Fatalf("live delivery changed: %+v", got)
				}
				if got := sent.FollowUp(expired); got.Recovery != RequestEmailCode || got.Attempt != sent.Attempt {
					t.Fatalf("expired: %+v", got)
				}
				retired := sent.FollowUp(replacement)
				if retired.Recovery != "" || retired.Attempt != sent.Attempt || retired.FollowUp(active) != retired {
					t.Fatalf("another delivery inherited the original suggestion: %+v", retired)
				}
			}
		})
	}
}

func TestFeedbackRetiresOnlyUnavailableActions(t *testing.T) {
	current := Snapshot{Selection: Selected, Account: "alice", Credential: "original", State: Ready}
	current.ProfileReview.Nickname = true
	next := current
	edit := CommandFailure{owner: commandOwner{scope: deviceOwner, device: current.selectionKey()}, Attempt: Attempt{Operation: CommandNickname, Outcome: Unconfirmed}, Recovery: CheckChange}
	if got := edit.FollowUp(next); got != edit {
		t.Fatal("active profile review retired unexpectedly")
	}
	next.ProfileReview = ProfileReview{Email: true}
	if got := edit.FollowUp(next); got.Recovery != "" || got.Attempt != edit.Attempt {
		t.Fatalf("another field kept nickname review active: %+v", got)
	}
	next.State, next.Failure.Code, next.Recovery = Denied, FailureCredentialRevoked, SignInAgain
	if got := edit.FollowUp(next); got.Code != FailureCredentialRevoked || got.Recovery != SignInAgain || got.Attempt != edit.Attempt {
		t.Fatalf("lost original edit after refusal: %+v", got)
	}
	login := CommandFailure{
		owner:    commandOwner{scope: deviceOwner, device: current.selectionKey()},
		Attempt:  Attempt{Operation: CommandLogin, Outcome: Confirmed},
		Code:     FailureStorage,
		Storage:  StorageFailure{Kind: StorageFull},
		Effect:   LoginNotSaved,
		Recovery: SignInAgain,
	}
	if got := login.FollowUp(current); got != login {
		t.Fatalf("unsaved login retired on same device: %+v", got)
	}
	unreadable := login.FollowUp(Snapshot{Selection: SelectionUnknown, State: StorageError})
	if unreadable.Recovery != CheckAccount || unreadable.FollowUp(current) != login {
		t.Fatalf("reloading the same account did not restore sign-in advice: %+v", unreadable)
	}
	switched := current
	switched.Account, switched.Credential = "bob", "replacement"
	if got := unreadable.FollowUp(switched); !got.SelectionChanged || got.Recovery != CheckAccount || got.Attempt != login.Attempt || got.FollowUp(current) != got {
		t.Fatalf("unsaved login survived selection change: %+v", got)
	}
}
