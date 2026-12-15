package desktop

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
)

const (
	maximumAccountCommandBytes = 2048
	invalidAccountRequest      = "invalid_account_request"
	accountRequestTooLarge     = "request_too_large"
	accountOperationBusy       = "account_operation_busy"
	accountOperationIDConflict = "account_operation_id_conflict"
	accountOperationLimit      = "account_operation_limit"
)

type AccountInput struct {
	Action           string `json:"action"`
	SwitchID         string `json:"switch_id,omitempty"`
	AccountID        string `json:"account_id,omitempty"`
	Nickname         string `json:"nickname,omitempty"`
	Challenge        string `json:"challenge,omitempty"`
	Username         string `json:"username,omitempty"`
	Password         string `json:"password,omitempty"`
	Email            string `json:"email,omitempty"`
	Code             string `json:"code,omitempty"`
	DeliveryRevision uint64 `json:"delivery_revision,omitempty"`
	Credential       string `json:"credential,omitempty"`
}
type AccountView struct {
	ResetLocal          string            `json:"reset_local,omitempty"`
	RetryLocal          string            `json:"retry_local,omitempty"`
	NicknameChangeLocal string            `json:"nickname_change_local,omitempty"`
	StoragePath         string            `json:"storage_path,omitempty"`
	Account             account.Snapshot  `json:"status"`
	Operation           *AccountOperation `json:"operation,omitempty"`
	ConfigFailure       *ConfigFailure    `json:"config_failure,omitempty"`
}

type AccountOperation struct {
	ID        string            `json:"id"`
	State     string            `json:"state"`
	Completed account.Operation `json:"completed,omitempty"`
	Error     *AccountFailure   `json:"error,omitempty"`
}

type AccountFailure struct {
	account.CommandFailure
	RetryLocal    string         `json:"retry_local,omitempty"`
	ConfigFailure *ConfigFailure `json:"config_failure,omitempty"`
}

func (view *AccountView) busy() bool {
	return view != nil && view.Operation != nil && view.Operation.State == "running"
}

func accountViewEqual(left, right *AccountView) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.ResetLocal == right.ResetLocal &&
		left.NicknameChangeLocal == right.NicknameChangeLocal &&
		left.RetryLocal == right.RetryLocal &&
		left.StoragePath == right.StoragePath &&
		left.Account.Equal(right.Account) &&
		reflect.DeepEqual(left.Operation, right.Operation) &&
		reflect.DeepEqual(left.ConfigFailure, right.ConfigFailure)
}

type officialAuthorizationGrant struct {
	ready             bool
	account           string
	credential        string
	ticketExpiresUnix int64
}

func officialGrantFromSnapshot(status account.Snapshot) officialAuthorizationGrant {
	if status.State != account.Ready {
		return officialAuthorizationGrant{}
	}
	var expires int64
	if !status.TicketExpires.IsZero() {
		expires = status.TicketExpires.UnixNano()
	}
	return officialAuthorizationGrant{
		ready:             true,
		account:           status.Account,
		credential:        status.Credential,
		ticketExpiresUnix: expires,
	}
}

func (a *Application) currentOfficialGrantLocked() officialAuthorizationGrant {
	if a.accountView == nil {
		return officialAuthorizationGrant{}
	}
	return officialGrantFromSnapshot(a.accountView.Account)
}

func (a *Application) recordOfficialAuthorizationFailureLocked(op *operation, view Share) {
	if op.officialFailureRecorded || view.State != Finished || view.Authorization == nil ||
		view.Authorization.Kind != engine.ShareOfficialAuthorization {
		return
	}
	op.officialFailureGrant = a.currentOfficialGrantLocked()
	op.officialFailureRecorded = true
}

func (a *Application) officialFailureGrantLocked(op *operation) officialAuthorizationGrant {
	if !op.officialFailureRecorded {
		op.officialFailureGrant = a.currentOfficialGrantLocked()
		op.officialFailureRecorded = true
	}
	return op.officialFailureGrant
}

func refreshesOfficialAuthorization(op account.Operation) bool {
	switch op {
	case account.CommandLogin, account.CommandCompleteLogin, account.CommandRegister,
		account.CommandResume, account.CommandVerify, account.CommandRefresh:
		return true
	default:
		return false
	}
}

func (a *Application) resumeOfficialAuthorizationLocked(explicitSuccess bool) {
	if a.closing {
		return
	}
	grant := a.currentOfficialGrantLocked()
	if !grant.ready {
		return
	}
	trigger := "account_updated"
	if explicitSuccess {
		trigger = "account_command"
	}
	for _, op := range a.operations {
		waiting, ok := op.phase.(awaitingAuthorization)
		if !ok || waiting.authority.Kind != engine.ShareOfficialAuthorization {
			continue
		}
		// Avoid re-admitting the same locally cached ticket that just failed on a relay
		// unless the user explicitly completed a fresh authorization action.
		if !explicitSuccess && waiting.rejectedGrant == grant {
			continue
		}
		a.deps.log("host.share_official_authorization_resumed", map[string]string{
			"operation_id": op.id,
			"trigger":      trigger,
		})
		a.admit(op)
	}
}

func showsAllowanceReset(status account.Snapshot) bool {
	if status.State != account.Ready || status.ResetAt.IsZero() {
		return false
	}
	return status.Allowance == serviceauthority.AllowanceAvailable ||
		status.Allowance == serviceauthority.AllowancePrioritySpent || status.Allowance == serviceauthority.AllowanceSpent
}

// A receipt may remain visible through later snapshots or a reconnect.
// Freeze an absolute local time once, so repainting cannot restart the wait.
func commandRetryLocal(issue account.CommandFailure, scheduled string, completed time.Time) string {
	switch issue.Recovery {
	case account.WaitForRetry:
		return scheduled
	case account.RetryLater:
		if issue.RetryAfterSeconds > 0 {
			until := completed.Local().Add(time.Duration(issue.RetryAfterSeconds) * time.Second)
			// Displaying a fractional deadline rounded down could invite an early retry.
			if until.Nanosecond() != 0 {
				until = until.Truncate(time.Second).Add(time.Second)
			}
			if until.Format(time.DateOnly) == completed.Local().Format(time.DateOnly) {
				return until.Format(time.TimeOnly)
			}
			return until.Format(time.DateTime)
		}
	}
	return ""
}

// Published snapshots can still be in use by a subscriber. Only replace the
// operation when the advice actually changes, leaving those snapshots intact.
func (op *AccountOperation) followUp(current account.Snapshot, scheduled string) *AccountOperation {
	if op == nil || op.Error == nil {
		return op
	}
	next := *op.Error
	next.CommandFailure = next.FollowUp(current)
	if next.Recovery == account.WaitForRetry {
		next.RetryLocal = scheduled
	} else if next.Recovery != account.RetryLater {
		next.RetryLocal = ""
	}
	if next == *op.Error {
		return op
	}
	updated := *op
	updated.Error = &next
	return &updated
}

func (a *Application) syncAccountLocked() <-chan struct{} {
	status, changed := a.deps.accounts.Snapshot()
	view := *a.accountView
	view.Account = status
	view.RetryLocal = ""
	if status.Recovery == account.WaitForRetry && !status.RetryAt.IsZero() {
		view.RetryLocal = status.RetryAt.Local().Format(time.TimeOnly)
	}
	view.ResetLocal = ""
	if showsAllowanceReset(status) {
		view.ResetLocal = status.ResetAt.Local().Format("2006-01-02 15:04 MST")
	}
	view.NicknameChangeLocal = ""
	if at := status.Profile.Nickname.NextChangeAt; at > 0 {
		view.NicknameChangeLocal = time.Unix(at, 0).Local().Format("2006-01-02 15:04:05 MST")
	}
	view.ConfigFailure = nil
	view.StoragePath = ""
	if status.State == account.StorageError {
		// Project only genuine sharing-configuration errors (such as empty
		// WINDSHARE_CONFIG_FILE), never local .account.json storage PathErrors.
		view.ConfigFailure = configFailure(string(account.FailureStorage), status.StorageErr)
		if view.ConfigFailure == nil {
			view.StoragePath = status.Failure.Storage.Path
		}
	}
	if updated := view.Operation.followUp(status, view.RetryLocal); updated != view.Operation {
		fields := diagnostics.Fields{
			"operation_id":      diagnostics.Text(updated.ID),
			"previous_recovery": diagnostics.Text(string(view.Operation.Error.Recovery)),
			"account_state":     diagnostics.Text(string(status.State)),
			"selection":         diagnostics.Text(string(status.Selection)),
			"previous_storage":  diagnostics.Text(string(view.Operation.Error.Storage.Kind)),
		}
		updated.Error.AddDiagnosticFields(fields)
		a.deps.log("host.account_feedback_changed", fields)
		view.Operation = updated
	}
	view.Account.StorageErr = nil
	a.accountView = &view
	return changed
}

func (a *Application) watchAccount() {
	if a.deps.accounts == nil {
		return
	}
	a.accountView = &AccountView{}
	a.accountReloads = make(chan string, 1)
	a.syncAccountLocked()
	a.readers.Go(func() {
		for {
			a.mu.Lock()
			changed := a.syncAccountLocked()
			a.resumeOfficialAuthorizationLocked(false)
			a.snapshotLocked()
			a.mu.Unlock()
			select {
			case <-a.lifetime.Done():
				return
			case <-changed:
			case requestID := <-a.accountReloads:
				err := a.deps.accounts.ReloadSelection(a.lifetime)
				fields := diagnostics.Fields{"request_id": diagnostics.Text(requestID)}
				account.DescribeFailure(err).AddDiagnosticFields(fields)
				a.deps.log("host.account_selection_reload_completed", fields)
			}
		}
	})
}

func (a *Application) requestAccountReload(requestID string) error {
	if a.closing {
		return engine.ErrClosed
	}
	if a.deps.accounts == nil {
		return account.ErrNotConfigured
	}
	// The pending read covers any further openings before it starts.
	select {
	case a.accountReloads <- requestID:
	default:
	}
	return nil
}

func (subscription *subscription) hideAccountView() {
	if subscription.releaseAccountView != nil {
		subscription.releaseAccountView()
		subscription.releaseAccountView = nil
	}
}

func (a *Application) setAccountView(subscription *subscription, request Request) Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	var err error
	switch {
	case request.AccountViewVisible == nil:
		err = errors.New("account_view_visible is required")
	case !*request.AccountViewVisible:
		subscription.hideAccountView()
	case a.closing:
		err = engine.ErrClosed
	case a.deps.accounts == nil:
		err = account.ErrNotConfigured
	case subscription.releaseAccountView == nil:
		subscription.releaseAccountView = a.deps.accounts.ObserveAccount()
	}
	reply := Message{Version: ProtocolVersion, ID: request.ID}
	if err != nil {
		reply.Error = failure("request_rejected", err)
	}
	a.logRequestResult(request, reply.Error)
	return reply
}

func (a *Application) accountCommand(request Request) error {
	if a.closing {
		return requestError{code: "host_closing", err: engine.ErrClosed}
	}
	if a.deps.accounts == nil {
		return requestError{code: "account_not_configured", err: account.ErrNotConfigured}
	}
	if request.Account == nil || !validOperation(request.OperationID) {
		return requestError{code: invalidAccountRequest, err: errors.New("account command and operation ID are required")}
	}
	encoded, err := json.Marshal(request.Account)
	if err != nil {
		return requestError{code: invalidAccountRequest, err: err}
	}
	defer clear(encoded)
	if len(encoded) > maximumAccountCommandBytes {
		return requestError{code: accountRequestTooLarge, err: errors.New("account command is too large")}
	}
	digest := sha256.Sum256(encoded)
	// Reconnects replay unacknowledged commands even when the original
	// submission is still running or occupied the last available slot.
	if previous, exists := a.accountRequests[request.OperationID]; exists {
		if previous != digest {
			return requestError{code: accountOperationIDConflict, err: errors.New("account operation ID reused")}
		}
		return nil
	}
	run := prepareAccountCommand(*request.Account)
	if run == nil {
		return requestError{code: invalidAccountRequest, err: errors.New("invalid account command")}
	}
	if a.accountView.busy() {
		return requestError{code: accountOperationBusy, err: errors.New("an account operation is already running")}
	}
	if len(a.accountRequests) >= maximumOperations {
		return requestError{code: accountOperationLimit, err: errors.New("account operation limit reached")}
	}
	a.accountRequests[request.OperationID] = digest
	view := *a.accountView
	view.Operation = &AccountOperation{ID: request.OperationID, State: "running"}
	a.accountView = &view
	action, operationID := request.Account.Action, request.OperationID
	a.work.Go(func() {
		ctx := account.WithOperationID(a.lifetime, operationID)
		completedOp, err := run(ctx, a.deps.accounts)
		completed := time.Now()
		a.mu.Lock()
		defer a.mu.Unlock()
		// Publish the identity and its command receipt together even if the observer coalesces updates.
		a.syncAccountLocked()
		result := &AccountOperation{ID: operationID, State: "succeeded"}
		if err == nil {
			result.Completed = completedOp
		} else {
			issue := account.ResolveCommandFailure(err, a.accountView.Account)
			result.State = "failed"
			result.Error = &AccountFailure{
				CommandFailure: issue,
				RetryLocal:     commandRetryLocal(issue, a.accountView.RetryLocal, completed),
				ConfigFailure:  configFailure(string(issue.Code), err),
			}
		}
		a.accountView.Operation = result
		fields := diagnostics.Fields{
			"operation_id": diagnostics.Text(operationID),
			"action":       diagnostics.Text(action),
			"state":        diagnostics.Text(result.State),
		}
		if result.Error != nil {
			result.Error.AddDiagnosticFields(fields)
		} else {
			result.Completed.AddSuccessDiagnosticFields(fields)
		}
		a.deps.log("host.account_completed", fields)
		a.resumeOfficialAuthorizationLocked(err == nil && refreshesOfficialAuthorization(result.Completed))
		a.snapshotLocked()
	})
	return nil
}

type accountCall struct {
	AccountInput
	revokeID [16]byte
}

// Dispatch is also the allowlist for request diagnostics. Rejected requests
// can contain arbitrary text in the action field, even before validation.
type accountHandler func(context.Context, accountService, accountCall) (account.Operation, error)

func accountHandlerFor(action account.Operation) accountHandler {
	if action == account.CommandEmail {
		return func(ctx context.Context, s accountService, c accountCall) (account.Operation, error) {
			return s.RequestEmail(ctx, c.Email)
		}
	}
	handle := directAccountHandlers[action]
	if handle == nil {
		return nil
	}
	return func(ctx context.Context, s accountService, c accountCall) (account.Operation, error) {
		return action, handle(ctx, s, c)
	}
}

var directAccountHandlers = map[account.Operation]func(context.Context, accountService, accountCall) error{
	account.CommandRegister: func(ctx context.Context, s accountService, _ accountCall) error { return s.Register(ctx) },
	account.CommandResume:   func(ctx context.Context, s accountService, _ accountCall) error { return s.ResumeRegistration(ctx) },
	account.CommandRefresh: func(ctx context.Context, s accountService, _ accountCall) error {
		_, err := s.RefreshOnce(ctx)
		return err
	},
	account.CommandRefreshProfile: func(ctx context.Context, s accountService, c accountCall) error {
		return s.RefreshProfile(ctx, c.AccountID, c.Credential)
	},
	account.CommandCompleteLogin: func(ctx context.Context, s accountService, c accountCall) error {
		return s.CompleteLogin(ctx, c.SwitchID)
	},
	account.CommandCancelLogin: func(ctx context.Context, s accountService, c accountCall) error {
		return s.CancelLogin(ctx, c.SwitchID)
	},
	account.CommandLogin: func(ctx context.Context, s accountService, c accountCall) error {
		return s.Login(ctx, c.Username, c.Password)
	},
	account.CommandPassword: func(ctx context.Context, s accountService, c accountCall) error {
		return s.SetPassword(ctx, c.AccountID, c.Username, c.Password)
	},
	account.CommandNickname: func(ctx context.Context, s accountService, c accountCall) error {
		return s.SetNickname(ctx, c.AccountID, c.Nickname)
	},
	account.CommandRequestProfileEmail: func(ctx context.Context, s accountService, c accountCall) error {
		return s.RequestProfileEmail(ctx, c.AccountID, c.Email)
	},
	account.CommandConfirmProfileEmail: func(ctx context.Context, s accountService, c accountCall) error {
		return s.ConfirmProfileEmail(ctx, c.AccountID, c.Challenge, c.Code)
	},
	account.CommandVerify: func(ctx context.Context, s accountService, c accountCall) error {
		return s.VerifyEmailCodeForDelivery(ctx, c.DeliveryRevision, c.Code)
	},
	account.CommandRevoke: func(ctx context.Context, s accountService, c accountCall) error {
		return s.RevokeCredential(ctx, c.AccountID, c.revokeID)
	},
}

// Validate the control envelope before reserving an operation ID. Field-level
// decisions such as password or email validity belong to the account service.
func prepareAccountCommand(input AccountInput) func(context.Context, accountService) (account.Operation, error) {
	action := account.Operation(input.Action)
	handle := accountHandlerFor(action)
	if handle == nil {
		return nil
	}
	call := accountCall{AccountInput: input}
	switch action {
	case account.CommandVerify:
		if input.DeliveryRevision == 0 {
			return nil
		}
	case account.CommandConfirmProfileEmail:
		if input.AccountID == "" || input.Challenge == "" {
			return nil
		}
	case account.CommandCompleteLogin, account.CommandCancelLogin:
		if input.SwitchID == "" {
			return nil
		}
	case account.CommandRevoke:
		raw, err := base64.RawURLEncoding.Strict().DecodeString(input.Credential)
		if err != nil || len(raw) != len(call.revokeID) {
			return nil
		}
		call.revokeID = [16]byte(raw)
	}
	return func(ctx context.Context, s accountService) (account.Operation, error) { return handle(ctx, s, call) }
}
