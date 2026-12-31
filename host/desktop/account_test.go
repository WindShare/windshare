package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account"
)

type controlledAccount struct {
	started  chan struct{}
	renewals int
	changed  chan struct{}
	status   account.Snapshot
	calls    atomic.Int32
	finished atomic.Bool
	reload   func(context.Context) error
}

func (service *controlledAccount) Snapshot() (account.Snapshot, <-chan struct{}) {
	if service.status.State != "" {
		return service.status, service.changed
	}
	return account.Snapshot{State: account.Pending}, service.changed
}
func (service *controlledAccount) ReloadSelection(ctx context.Context) error {
	return service.reload(ctx)
}
func (service *controlledAccount) ObserveAccount() func() {
	service.renewals++
	return func() { service.renewals-- }
}
func (*controlledAccount) RefreshOnce(context.Context) (account.RefreshOutcome, error) {
	return account.RefreshSucceeded, nil
}
func (*controlledAccount) Register(context.Context) error                       { return nil }
func (*controlledAccount) RefreshProfile(context.Context, string, string) error { return nil }
func (*controlledAccount) ResumeRegistration(context.Context) error             { return nil }
func (service *controlledAccount) Login(ctx context.Context, _, _ string) error {
	service.calls.Add(1)
	close(service.started)
	<-ctx.Done()
	service.finished.Store(true)
	return ctx.Err()
}
func (*controlledAccount) SetPassword(context.Context, string, string, string) error { return nil }
func (*controlledAccount) SetNickname(context.Context, string, string) error         { return nil }
func (*controlledAccount) RequestProfileEmail(context.Context, string, string) error { return nil }
func (*controlledAccount) ConfirmProfileEmail(context.Context, string, string, string) error {
	return nil
}
func (*controlledAccount) RequestEmail(context.Context, string) (account.Operation, error) {
	return account.CommandEmail, nil
}
func (*controlledAccount) VerifyEmailCodeForDelivery(context.Context, uint64, string) error {
	return nil
}
func (*controlledAccount) RevokeCredential(context.Context, string, [16]byte) error { return nil }

type verificationCapture struct {
	*controlledAccount
	revision uint64
	code     string
}

func (capture *verificationCapture) VerifyEmailCodeForDelivery(_ context.Context, revision uint64, code string) error {
	capture.revision, capture.code = revision, code
	return nil
}

func TestVerificationRequiresTheDisplayedDelivery(t *testing.T) {
	for _, input := range []AccountInput{
		{Action: "verify", Code: "typed"},
		{Action: "confirm_profile_email", AccountID: "account", Code: "typed"},
		{Action: "confirm_profile_email", Challenge: "delivery", Code: "typed"},
	} {
		if prepareAccountCommand(input) != nil {
			t.Fatalf("%s accepted a code without its delivery owner", input.Action)
		}
	}
	input := AccountInput{Action: "verify", DeliveryRevision: 17, Code: "typed"}
	run := prepareAccountCommand(input)
	if run == nil {
		t.Fatal("rejected a bound verification")
	}
	capture := &verificationCapture{}
	operation, err := run(t.Context(), capture)
	if err != nil || operation != account.CommandVerify || capture.revision != input.DeliveryRevision || capture.code != input.Code {
		t.Fatal("lost the editor's delivery or code")
	}
}

type recoveringRegistration struct{ *controlledAccount }

func (recoveringRegistration) RequestEmail(context.Context, string) (account.Operation, error) {
	return account.CommandResume, nil
}

func TestRegistrationRecoveryPublishesEffectiveOperation(t *testing.T) {
	app := newApplication("test", dependencies{
		accounts: recoveringRegistration{&controlledAccount{changed: make(chan struct{})}},
		log:      func(string, any) {}, close: func(context.Context) error { return nil },
	})
	t.Cleanup(func() { _ = app.close() })
	reply := app.execute(Request{ID: "request", OperationID: "recover", Command: "account", Account: &AccountInput{Action: "email"}})
	if reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	op := app.snapshot().Account.Operation
	if op == nil || op.ID != "recover" || op.State != "succeeded" || op.Completed != account.CommandResume {
		t.Fatalf("recovery presented as delivery: %+v", op)
	}
}

func TestAccountSelectionReloadCoalescesOpenings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var reloads atomic.Int32
		service := &controlledAccount{changed: make(chan struct{}), reload: func(ctx context.Context) error {
			reloads.Add(1)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		app := newApplication("test", dependencies{
			accounts: service, log: func(string, any) {}, close: func(context.Context) error { return nil },
		})
		t.Cleanup(func() { _ = app.close() })

		request := Request{ID: "open", Command: "reload_account_selection"}
		if reply := app.execute(request); reply.Error != nil || reply.Snapshot.Account.Operation != nil {
			t.Fatalf("opening the account should not submit an account operation: %+v", reply)
		}
		synctest.Wait()
		if reloads.Load() != 1 {
			t.Fatal("account selection reload did not start")
		}

		for _, id := range []string{"reopen", "reopen-again"} {
			request.ID = id
			if reply := app.execute(request); reply.Error != nil {
				t.Fatalf("reopening the account was rejected: %+v", reply)
			}
		}
		close(release)
		synctest.Wait()
		if reloads.Load() != 2 || service.renewals != 0 {
			t.Fatalf("want one queued reload and no renewal, got %d reloads and %d renewals", reloads.Load(), service.renewals)
		}
	})
}

type switchedAccountStore struct {
	account.MemoryStore
	reads atomic.Int32
}

func (store *switchedAccountStore) Load(context.Context) (account.Record, error) {
	id := [16]byte{byte(store.reads.Add(1))}
	return account.Record{Credential: &account.Credential{Account: id, ID: id}}, nil
}

func TestSupersededEditorPublishesSelectionWithoutReread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &switchedAccountStore{}
		service, err := account.New(account.Config{
			URL: "https://account.invalid", Root: [32]byte{1}, Store: store, Client: revokedAccountClient{},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		before, _ := service.Snapshot()
		app := newApplication("test", dependencies{
			accounts: service, log: func(string, any) {}, close: func(context.Context) error { return nil },
		})
		t.Cleanup(func() { _ = app.close() })

		reply := app.execute(Request{
			ID: "submit", OperationID: "edit", Command: "account",
			Account: &AccountInput{Action: "nickname", AccountID: before.Account},
		})
		if reply.Error != nil {
			t.Fatal(reply.Error)
		}
		synctest.Wait()
		view := app.snapshot().Account
		if view.Account.Account == "" || view.Account.Account == before.Account || view.Account.Active || store.reads.Load() != 2 {
			t.Fatalf("wrong selection or redundant reload: %+v, reads=%d", view.Account, store.reads.Load())
		}
		if view.Operation == nil || view.Operation.ID != "edit" || view.Operation.Error == nil || !view.Operation.Error.SelectionChanged {
			t.Fatalf("switch lost the editor's receipt: %+v", view.Operation)
		}
	})
}

func TestAccountViewRenewalFollowsItsControlSubscription(t *testing.T) {
	service := &controlledAccount{changed: make(chan struct{})}
	app := newApplication("test", dependencies{
		accounts: service, log: func(string, any) {}, close: func(context.Context) error { return nil },
	})
	t.Cleanup(func() { _ = app.close() })

	if result := app.execute(Request{Command: "list"}); result.Error != nil || service.renewals != 0 {
		t.Fatal("reading a snapshot started account renewal")
	}
	first, disconnectFirst := app.subscribe()
	defer disconnectFirst()
	second, disconnectSecond := app.subscribe()
	defer disconnectSecond()
	visible := true
	request := Request{ID: "1", Command: "set_account_view", AccountViewVisible: &visible}
	for _, current := range []*subscription{first, first, second} {
		if result := app.setAccountView(current, request); result.Error != nil {
			t.Fatalf("account view rejected: %+v", result)
		}
	}
	if service.renewals != 2 || app.snapshot().Account.Operation != nil {
		t.Fatalf("view should own one renewal independently of the form: %d", service.renewals)
	}
	visible = false
	if result := app.setAccountView(first, request); result.Error != nil || service.renewals != 1 {
		t.Fatalf("hiding a view affected another subscription: %+v", result)
	}
	disconnectSecond()
	if service.renewals != 0 {
		t.Fatal("disconnect left a renewal running")
	}
}

// The desktop may only observe the final snapshot, including when two submissions have the same outcome.
func TestAccountCompletionIdentifiesItsSubmission(t *testing.T) {
	var request requestResultLog
	app := newApplication("test", dependencies{
		accounts: failingAccount{&controlledAccount{changed: make(chan struct{})}, context.DeadlineExceeded},
		log: func(event string, data any) {
			if event == "host.request_result" {
				request = data.(requestResultLog)
			}
		},
		close: func(context.Context) error { return nil },
	})
	t.Cleanup(func() { _ = app.close() })
	for _, test := range []struct{ id, action, state string }{
		{"register", "register", "failed"}, {"resume", "resume", "succeeded"}, {"refresh", "refresh", "succeeded"},
		{"review", "refresh_profile", "succeeded"},
		{"email-1", "email", "succeeded"}, {"email-2", "email", "succeeded"},
		{"nickname", "nickname", "succeeded"}, {"send-code", "request_profile_email", "succeeded"},
		{"confirm-code", "confirm_profile_email", "succeeded"}, {"revoke", "revoke", "succeeded"},
	} {
		input := &AccountInput{Action: test.action}
		if input.Action == "confirm_profile_email" {
			input.AccountID, input.Challenge = "account", "delivery"
		}
		if input.Action == "revoke" {
			credential := [16]byte{1}
			input.Credential = base64.RawURLEncoding.EncodeToString(credential[:])
		}
		result := app.execute(Request{ID: "transport-" + test.id, OperationID: test.id, Command: "account", Account: input})
		if result.Error != nil {
			t.Fatal(result.Error)
		}
		app.work.Wait()
		if request.Action != test.action || request.OperationID != test.id || !request.Accepted {
			t.Fatalf("request diagnostics lost action or operation: %+v", request)
		}
		view := app.snapshot().Account
		if view.ResetLocal != "" {
			t.Fatalf("zero reset time formatted as %q", view.ResetLocal)
		}
		if view.busy() || view.Operation.ID != test.id || view.Operation.State != test.state ||
			(view.Operation.Error != nil) != (test.state == "failed") {
			t.Fatalf("unexpected completion: %+v", view.Operation)
		}
	}
}

func TestAccountRequestRejectionsDoNotCreateReceipts(t *testing.T) {
	var logged requestResultLog
	app := newApplication("test", dependencies{
		accounts: &controlledAccount{changed: make(chan struct{})},
		log: func(event string, fields any) {
			if event == "host.request_result" {
				logged = fields.(requestResultLog)
			}
		},
		close: func(context.Context) error { return nil },
	})
	t.Cleanup(func() { _ = app.close() })

	const private = "private-input"
	for _, tc := range []struct {
		id           string
		input        *AccountInput
		code, action string
	}{
		{"missing", nil, "invalid_account_request", ""},
		{"", &AccountInput{Action: "register"}, "invalid_account_request", "register"},
		{"unknown", &AccountInput{Action: private}, "invalid_account_request", ""},
		{"receipt-only", &AccountInput{Action: "revoke_current"}, invalidAccountRequest, ""},
		{"", &AccountInput{Action: "refresh_profile"}, invalidAccountRequest, "refresh_profile"},
		{"revoke", &AccountInput{Action: "revoke", Credential: private}, "invalid_account_request", "revoke"},
		{"oversize", &AccountInput{Action: "login", Password: private + strings.Repeat("x", maximumAccountCommandBytes)}, "request_too_large", "login"},
	} {
		reply := app.execute(Request{ID: "req-" + tc.id, OperationID: tc.id, Command: "account", Account: tc.input})
		if reply.Error == nil || reply.Error.Code != tc.code || reply.Error.EngineCode != "" || reply.Snapshot != nil {
			t.Fatalf("%q: unexpected reply: %+v", tc.id, reply)
		}
		if logged.Accepted || logged.ErrorCode != tc.code || logged.Action != tc.action ||
			logged.RequestID != reply.ID || logged.OperationID != tc.id || strings.Contains(reply.Error.Message, private) {
			t.Fatalf("%q: incorrect or unsafe rejection details: %+v", tc.id, logged)
		}
	}
	if len(app.accountRequests) != 0 || app.snapshot().Account.Operation != nil {
		t.Fatal("an invalid request reserved an ID or started account work")
	}
}

func TestAccountOperationLimitPreservesLastReceiptAndReplay(t *testing.T) {
	app := newApplication("test", dependencies{
		accounts: &controlledAccount{changed: make(chan struct{})},
		log:      func(string, any) {}, close: func(context.Context) error { return nil },
	})
	t.Cleanup(func() { _ = app.close() })
	// Only the last slot matters. Avoid executing a whole session of commands.
	for i := 1; i < maximumOperations; i++ {
		app.accountRequests[strconv.Itoa(i)] = [32]byte{}
	}
	last := Request{ID: "last", OperationID: "refresh", Command: "account", Account: &AccountInput{Action: "refresh"}}
	if reply := app.execute(last); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	app.work.Wait()
	next := last
	next.OperationID = "new"
	if reply := app.execute(next); reply.Error == nil || reply.Error.Code != "account_operation_limit" {
		t.Fatalf("new command at capacity: %+v", reply.Error)
	}
	last.ID = "reconnected"
	reply := app.execute(last)
	if reply.Error != nil || reply.Snapshot.Account.Operation.ID != last.OperationID || reply.Snapshot.Account.Operation.State != "succeeded" {
		t.Fatalf("replay did not preserve the completed operation: %+v", reply)
	}
}

func TestAccountCommandReplayAndShutdownOwnOneCancelableOperation(t *testing.T) {
	service := &controlledAccount{started: make(chan struct{}), changed: make(chan struct{})}
	var completion diagnostics.Fields
	app := newApplication("test", dependencies{
		accounts: service,
		log: func(event string, data any) {
			if event == "host.account_completed" {
				completion = data.(diagnostics.Fields)
			}
		},
		close: func(context.Context) error {
			if !service.finished.Load() {
				t.Error("engine closed before account command joined")
			}
			return nil
		},
	})
	t.Cleanup(func() { _ = app.close() })
	request := Request{ID: "1", OperationID: "account-login", Command: "account", Account: &AccountInput{
		Action: "login", Username: "alice", Password: "correct horse battery",
	}}
	if result := app.execute(request); result.Error != nil || !result.Snapshot.Account.busy() || result.Snapshot.Account.Operation.ID != request.OperationID {
		t.Fatalf("login was not accepted asynchronously: %+v", result)
	}
	select {
	case <-service.started:
	case <-time.After(time.Second):
		t.Fatal("login did not start")
	}
	if result := app.execute(request); result.Error != nil {
		t.Fatal(result.Error)
	}
	conflicting := request
	input := *request.Account
	input.Username = "bob"
	conflicting.Account = &input
	if result := app.execute(conflicting); result.Error == nil || result.Error.Code != "account_operation_id_conflict" {
		t.Fatalf("conflicting replay: %+v", result.Error)
	}
	other := request
	other.OperationID = "account-login-2"
	if result := app.execute(other); result.Error == nil || result.Error.Code != "account_operation_busy" {
		t.Fatalf("concurrent operation: %+v", result.Error)
	}
	if result := app.execute(Request{Command: "list"}); result.Error != nil || !result.Snapshot.active() {
		t.Fatal("account work blocked host snapshots or lost activity")
	}
	if err := app.close().Err; err != nil {
		t.Fatal(err)
	}
	if service.calls.Load() != 1 {
		t.Fatal("replay duplicated login")
	}
	if completion["state"].Text() != "canceled" || completion["error_code"].Text() != string(account.FailureCanceled) {
		t.Fatalf("shutdown cancellation misreported: %v", completion)
	}
	if result := app.execute(other); result.Error == nil || result.Error.Code != "host_closing" {
		t.Fatalf("closed host: %+v", result.Error)
	}
}

func TestAccountRetryTimeBelongsToTheRecoveryAction(t *testing.T) {
	completed := time.Date(2026, 11, 21, 23, 59, 10, 0, time.Local)
	deadline := completed.Add(time.Minute)
	status := account.Snapshot{State: account.Unavailable, Active: true, Recovery: account.WaitForRetry, RetryAt: deadline}
	service := &controlledAccount{changed: make(chan struct{}), status: status}
	app := &Application{deps: dependencies{accounts: service}, accountView: &AccountView{}}
	app.syncAccountLocked()
	view := app.accountView
	var receipt account.CommandFailure
	receipt.Code = account.FailureRateLimited
	receipt.RetryAfterSeconds = 45
	receipt.Recovery = account.WaitForRetry
	if got := commandRetryLocal(receipt, view.RetryLocal, completed); got != deadline.Format(time.TimeOnly) {
		t.Fatalf("expected the actual background schedule, got %q", got)
	}
	receipt.Recovery = account.RetryLater
	if got := commandRetryLocal(receipt, view.RetryLocal, completed); got != "23:59:55" {
		t.Fatalf("manual action inherited a background schedule: %q", got)
	}
	receipt.RetryAfterSeconds = 50
	if got := commandRetryLocal(receipt, view.RetryLocal, completed.Add(time.Millisecond)); got != "2026-11-22 00:00:01" {
		t.Fatalf("manual deadline lost the day or rounded down: %q", got)
	}
	receipt.Recovery = account.CheckAccount
	if got := commandRetryLocal(receipt, view.RetryLocal, completed); got != "" {
		t.Fatalf("unrelated recovery inherited a retry deadline: %q", got)
	}
	service.status = account.Snapshot{State: account.Ready, RetryAt: deadline}
	app.syncAccountLocked()
	if app.accountView.RetryLocal != "" {
		t.Fatal("ordinary renewal appeared as a scheduled retry")
	}
}

func TestAccountViewProjectsUsableAllowanceAndReset(t *testing.T) {
	resetAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	wantFormatted := resetAt.Local().Format("2006-01-02 15:04 MST")
	for _, tc := range []struct {
		name       string
		status     account.Snapshot
		wantReset  string
		wantUsable bool
	}{
		{
			name:       "ready available",
			status:     account.Snapshot{Selection: account.Selected, State: account.Ready, Allowance: serviceauthority.AllowanceAvailable, ResetAt: resetAt},
			wantReset:  wantFormatted,
			wantUsable: true,
		},
		{
			name:       "ready priority spent",
			status:     account.Snapshot{Selection: account.Selected, State: account.Ready, Allowance: serviceauthority.AllowancePrioritySpent, ResetAt: resetAt},
			wantReset:  wantFormatted,
			wantUsable: true,
		},
		{
			name:      "ready spent",
			status:    account.Snapshot{Selection: account.Selected, State: account.Ready, Allowance: serviceauthority.AllowanceSpent, ResetAt: resetAt},
			wantReset: wantFormatted,
		},
		{
			name:      "ready stale omits past reset",
			status:    account.Snapshot{Selection: account.Selected, State: account.Ready, Allowance: serviceauthority.AllowanceStale, ResetAt: resetAt},
			wantReset: "",
		},
		{
			name:      "ready unknown allowance omits reset",
			status:    account.Snapshot{Selection: account.Selected, State: account.Ready, ResetAt: resetAt},
			wantReset: "",
		},
		{
			name:      "non-ready omits reset",
			status:    account.Snapshot{Selection: account.Selected, State: account.Unavailable, Allowance: serviceauthority.AllowanceAvailable, ResetAt: resetAt},
			wantReset: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newApplication("test", dependencies{
				accounts: &controlledAccount{changed: make(chan struct{}), status: tc.status},
				log:      func(string, any) {},
				close:    func(context.Context) error { return nil },
			})
			t.Cleanup(func() { _ = app.close() })
			view := app.snapshot().Account
			if view.HasUsableAllowance != tc.wantUsable {
				t.Fatalf("HasUsableAllowance = %t, want %t", view.HasUsableAllowance, tc.wantUsable)
			}
			if got := view.ResetLocal; got != tc.wantReset {
				t.Fatalf("ResetLocal = %q, want %q", got, tc.wantReset)
			}
		})
	}
}

type readOnlyAccount struct{}

func (readOnlyAccount) Load(context.Context) (account.Record, error) {
	return account.Record{Credential: &account.Credential{Account: [16]byte{1}, ID: [16]byte{2}}}, nil
}

func (readOnlyAccount) Update(context.Context, func(account.Record) (account.Record, error)) (account.Record, error) {
	return account.Record{}, &fs.PathError{Op: "open", Path: "private.account.json.lock", Err: fs.ErrPermission}
}

type revokedAccountClient struct{}

func (revokedAccountClient) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(`{"kind":"denied","reason":"credential_revoked"}`))}, nil
}

func TestRefreshReceiptPreservesRefusalAndFailedPersistence(t *testing.T) {
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := account.New(account.Config{
		Diagnostics: stream.Sink(),
		URL:         "https://account.invalid", Root: [32]byte{1}, Store: readOnlyAccount{}, Client: revokedAccountClient{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	app := newApplication("test", dependencies{
		accounts: service, log: func(string, any) {}, close: func(context.Context) error { return nil },
	})
	defer func() { _ = app.close() }()
	req := Request{ID: "transport", OperationID: "refresh-1", Command: "account", Account: &AccountInput{Action: "refresh"}}
	if result := app.execute(req); result.Error != nil {
		t.Fatal(result.Error)
	}
	app.work.Wait()
	view := app.snapshot().Account
	if view.Account.State != account.Denied || view.Account.Failure.Code != account.FailureCredentialRevoked {
		t.Fatalf("denial did not survive a failed write: %+v", view.Account)
	}
	data, err := json.Marshal(view.Operation)
	if err != nil {
		t.Fatal(err)
	}
	var receipt AccountOperation
	if err := json.Unmarshal(data, &receipt); err != nil || receipt.Error == nil || receipt.Error.Code != account.FailureCredentialRevoked ||
		receipt.Error.Storage.Kind != account.StorageWriteDenied || receipt.Error.Recovery != account.SignInIfConfigured ||
		view.Account.Recovery != account.SignInIfConfigured || strings.Contains(string(data), "private.account.json") {
		t.Fatalf("unexpected receipt: %s (%v)", data, err)
	}
	stream.Close()
	var received bool
	for event := range stream.Records() {
		data, err := json.Marshal(event.Payload())
		if err != nil || strings.Contains(string(data), "private.account.json") {
			t.Fatalf("unsafe account event %s", event.Name())
		}
		if event.Name() == "account_refresh_attempt_completed" {
			p := event.Payload()
			received = p.Get("operation_id").Text() == req.OperationID && p.Get("action").Text() == req.Account.Action &&
				p.Get("recovery").Text() == string(receipt.Error.Recovery)
		}
	}
	if !received {
		t.Fatal("host receipt and engine trace must identify the same request and recovery")
	}
}

func TestHostPublishesFeedbackChangesWithoutMutatingSnapshots(t *testing.T) {
	selected := account.Snapshot{Selection: account.Selected, State: account.Ready, Account: "alice", Credential: "first"}
	receipt := account.CommandFailure{
		Attempt: account.Attempt{Operation: account.CommandNickname, Outcome: account.Unconfirmed},
		Code:    account.FailureTimeout, Recovery: account.CheckChange,
	}
	selected.ProfileReview.Nickname = true
	op := &AccountOperation{ID: "nickname", State: "failed", Error: &AccountFailure{CommandFailure: receipt}}
	service := &controlledAccount{status: selected}
	var updates int
	app := &Application{deps: dependencies{accounts: service, log: func(event string, data any) {
		if event == "host.account_feedback_changed" && data.(diagnostics.Fields)["operation_id"].Text() == op.ID {
			updates++
		}
	}}, accountView: &AccountView{Account: selected, Operation: op}}
	app.syncAccountLocked()
	if app.accountView.Operation != op {
		t.Fatal("unchanged review replaced the receipt")
	}
	service.status.ProfileReview.Nickname = false
	app.syncAccountLocked()
	changed := app.accountView.Operation
	if changed.ID != op.ID || changed.Error.Recovery != "" || changed.Error.Attempt != receipt.Attempt {
		t.Fatalf("retired review remained actionable: %+v", changed.Error)
	}
	service.status = selected
	app.syncAccountLocked()
	if app.accountView.Operation != changed || op.Error.CommandFailure != receipt || updates != 1 {
		t.Fatal("an earlier snapshot changed or its feedback was revived")
	}
}
