package account

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

// LoginContext describes what can be said about the saved sign-in while
// another one awaits storage. A selected account need not have usable quota.
type LoginContext string

const (
	LoginSelectionUnknown LoginContext = "selection_unknown"
	LoginSignedOut        LoginContext = "signed_out"
	LoginSameAccount      LoginContext = "same_account"
	LoginSelectedOnly     LoginContext = "selected_only"
	LoginShareReady       LoginContext = "share_ready"
)

// ID binds stale UI events to this issuance, even on a repeat sign-in.
type LoginSwitch struct {
	ID        string       `json:"id"`
	Username  string       `json:"username"`
	Context   LoginContext `json:"context"`
	ExpiresAt uint64       `json:"expires_at"`
}

type pendingLogin struct {
	origin   commandTrace
	id       string
	username string
	issued   session
	expiry   *time.Timer
}

// Background setup cannot sign in a device until a credential is installed.
// Use the same comparison when staging, reloading and committing a login.
func (record Record) sameLoginSelection(other Record) bool {
	return record.Credential == nil && other.Credential == nil || record.sameDevice(other)
}

func (service *Service) reconcileLoginLocked(next Record) {
	pending := service.workflow.login
	if pending == nil {
		return
	}
	switch {
	case !service.record.sameLoginSelection(next):
		if credential := next.Credential; credential != nil && credential.Account == pending.issued.Account && credential.ID == pending.issued.Credential {
			service.discardLoginLocked("completed")
		} else {
			service.discardLoginLocked("selection_changed")
		}
	case next.Credential == nil && !service.record.sameSetup(next):
		service.emitLoginSwitchLocked("retained_during_setup")
	}
}

func (pending *pendingLogin) snapshot(current Snapshot) LoginSwitch {
	return LoginSwitch{
		ID: pending.id, Username: pending.username, ExpiresAt: pending.issued.ExpiresAt,
		Context: current.loginContext(pending.issued.Account),
	}
}

func (s Snapshot) loginContext(target [16]byte) LoginContext {
	switch {
	case s.Selection == SelectionUnknown:
		return LoginSelectionUnknown
	case s.Selection == SignedOut:
		return LoginSignedOut
	case s.Account == base64.RawURLEncoding.EncodeToString(target[:]):
		return LoginSameAccount
	case s.State == Ready && (s.Allowance == serviceauthority.AllowanceAvailable || s.Allowance == serviceauthority.AllowancePrioritySpent):
		return LoginShareReady
	default:
		return LoginSelectedOnly
	}
}

func (service *Service) Login(ctx context.Context, username, password string) (err error) {
	var previous Record
	ctx = service.commandContext(ctx, CommandLogin)
	defer func() { err = service.finishCommand(ctx, CommandLogin, previous, err) }()
	if service == nil {
		return ErrNotConfigured
	}
	canonical, err := serviceauthority.NormalizeUsername(username)
	if err != nil {
		return &fault{Kind: "invalid"}
	}
	if !serviceauthority.ValidLoginPassword(password) {
		return errInvalidLogin
	}
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	previous, err = service.syncSelection(ctx, service.load, nil)
	if err != nil {
		return err
	}
	verifier, err := serviceauthority.DerivePasswordVerifier(serviceauthority.PasswordRoleAccount, canonical, password)
	if err != nil {
		return &fault{Kind: "invalid"}
	}
	var result session
	if err := service.call(ctx, "/v1/accounts/login", "", struct {
		Username         string `json:"username"`
		PasswordVerifier string `json:"password_verifier"`
	}{canonical, verifier}, &result); err != nil {
		// Only login authenticates a password. The other endpoints use the saved device credential.
		if remote, ok := errors.AsType[*fault](err); ok && remote.Kind == "denied" && remote.Reason == denialCredentials {
			return fmt.Errorf("%w: %w", errInvalidLogin, err)
		}
		return err
	}
	return service.commitLogin(ctx, previous, canonical, result)
}

// The command and its recovery action can be observed at different times.
// Bind the receipt to this issuance even if another login has since failed.
type loginCommitFailure struct {
	id    string
	cause error
}

func (e *loginCommitFailure) Error() string { return e.cause.Error() }
func (e *loginCommitFailure) Unwrap() error { return e.cause }

func (service *Service) commitLogin(ctx context.Context, previous Record, username string, issued session) error {
	err := service.install(ctx, previous, issued, sessionLogin)
	if remoteOutcome(err) != Confirmed || writeApplied(err) || describeStorageFailure(err).Kind == "" {
		return err
	}
	id := service.retainLogin(ctx, previous, username, issued)
	return &loginCommitFailure{id: id, cause: err}
}

func (service *Service) retainLogin(ctx context.Context, previous Record, username string, issued session) string {
	id := base64.RawURLEncoding.EncodeToString(issued.Credential[:])
	service.mu.Lock()
	defer service.mu.Unlock()
	lifetime := time.Unix(int64(issued.ExpiresAt), 0).Sub(service.config.Now())
	if service.ctx.Err() != nil || !previous.sameLoginSelection(service.record) || lifetime <= 0 {
		return id
	}
	// A failed request or an unverifiable reply never reaches this point.
	// Retrying the same issuance keeps its original trace and expiration.
	if pending := service.workflow.login; pending != nil {
		if pending.id == id {
			return id
		}
		service.discardLoginLocked("replaced")
	}
	pending := &pendingLogin{origin: traceOf(ctx), id: id, username: username, issued: issued}
	service.workflow.login = pending
	// No idle polling. The timer only exists after a verified login failed to commit.
	pending.expiry = time.AfterFunc(lifetime, func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		if service.workflow.login == pending {
			service.discardLoginLocked("expired")
		}
	})
	service.emitLoginSwitchLocked("pending_save")
	service.notifyLocked()
	return id
}

func (service *Service) emitLoginSwitchLocked(reason string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"reason": diagnostics.Text(reason)}
	service.workflow.login.origin.addTo(fields)
	service.emitDiagnostic("account_login_switch_changed", fields)
}

func (service *Service) discardLoginLocked(reason string) {
	if pending := service.workflow.login; pending != nil {
		pending.expiry.Stop()
		service.emitLoginSwitchLocked(reason)
		service.workflow.login = nil
		service.notifyLocked()
	}
}

func (service *Service) pendingLoginLocked() *pendingLogin {
	if pending := service.workflow.login; pending != nil && service.config.Now().Unix() >= int64(pending.issued.ExpiresAt) {
		service.discardLoginLocked("expired")
	}
	if service.commitUnresolvedLocked() {
		return nil
	}
	return service.workflow.login
}

func (service *Service) CancelLogin(ctx context.Context, id string) (err error) {
	ctx = service.commandContext(ctx, CommandCancelLogin)
	var previous Record
	defer func() { err = service.finishCommand(ctx, CommandCancelLogin, previous, err) }()
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	service.mu.Lock()
	defer service.mu.Unlock()
	previous = service.record
	pending := service.pendingLoginLocked()
	if pending == nil || pending.id != id {
		return ErrSuperseded
	}
	ctx = service.withCommandOrigin(ctx, pending.origin.id)
	service.discardLoginLocked("cancelled")
	return nil
}

func (service *Service) CompleteLogin(ctx context.Context, id string) (err error) {
	var previous Record
	ctx = service.commandContext(ctx, CommandCompleteLogin)
	defer func() { err = service.finishCommand(ctx, CommandCompleteLogin, previous, err) }()
	if err := service.lockOperation(ctx); err != nil {
		return err
	}
	defer func() { <-service.operation }()
	service.mu.Lock()
	previous = service.record
	pending := service.pendingLoginLocked()
	service.mu.Unlock()
	if pending == nil || pending.id != id {
		return ErrSuperseded
	}
	ctx = service.withCommandOrigin(ctx, pending.origin.id)
	// install re-verifies the ticket and compares the selection inside the
	// store transaction. No second login request or read/write race.
	err = service.commitLogin(ctx, previous, pending.username, pending.issued)
	completed := err == nil || writeApplied(err)
	if completed || describeStorageFailure(err).Kind == "" {
		service.mu.Lock()
		if service.workflow.login == pending {
			if completed {
				service.discardLoginLocked("completed")
			} else {
				service.discardLoginLocked("invalidated")
			}
		}
		service.mu.Unlock()
	}
	return err
}
