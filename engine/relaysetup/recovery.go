package relaysetup

import (
	"context"
	"errors"
	"net/http"
)

// RecoveryAction describes what the last observed transaction permits, rather
// than equating every persisted checkpoint with a resumable installation.
type RecoveryAction string

const (
	RecoveryUnknown     RecoveryAction = "unknown"
	RecoveryRestart     RecoveryAction = "restart"
	RecoveryContinue    RecoveryAction = "continue"
	RecoveryCancel      RecoveryAction = "cancel"
	RecoveryRetryCancel RecoveryAction = "retry_cancel"
	RecoveryRevoke      RecoveryAction = "revoke"
	RecoveryBlocked     RecoveryAction = "blocked"
	// A key submission may offer a switch without acquiring cancellation authority.
	RecoveryReplace RecoveryAction = "replace"
)

type Recovery struct {
	Action                RecoveryAction
	RelayURL, OperationID string
}

// SetupError carries the workflow's last transaction outcome to its caller.
// Reading storage again to explain an interruption could block shutdown and
// describe a different operation started after this one finished.
type SetupError struct {
	Recovery Recovery
	cause    error
}

func (failure *SetupError) Error() string {
	// The receipt identifies why setup ended. Keep the broader supersession
	// error in the chain without suggesting installation might have succeeded.
	if failure.Recovery.Action == RecoveryRevoke && errors.Is(failure.cause, ErrSetupSuperseded) {
		return ErrRevocationPending.Error()
	}
	return failure.cause.Error()
}

func (failure *SetupError) Unwrap() error { return failure.cause }

// SuggestAccessKey recommends an alternative, never authorizes a replacement.
// A key can avoid console pairing, but cannot fix a direct connection to the
// relay itself. Users can still save a key while the relay is offline.
func (failure *SetupError) SuggestAccessKey() bool {
	action := failure.Recovery.Action
	if action != RecoveryRestart && action != RecoveryContinue {
		return false
	}
	if errors.Is(failure, ErrPublicAddress) || errors.Is(failure, ErrDenied) {
		return true
	}
	if action == RecoveryContinue {
		return ConnectionProblemOf(failure) != ""
	}
	if transport, ok := errors.AsType[*transportError](failure); ok {
		return transport.method == http.MethodPost || transport.route == routeProxy
	}
	return ConnectionProblemOf(failure).IsProxy()
}

// recoveryStore observes existing transactions only; it performs no extra I/O.
// Each Run owns one instance, so concurrent cancellation cannot overwrite the
// failed run's receipt before its caller consumes it.
type recoveryStore struct {
	Store
	request  Request
	recovery Recovery
	ownedID  string
	isolated []RecordIssue
}

func (store *recoveryStore) Load() (Snapshot, error) {
	saved, err := store.Store.Load()
	if err != nil {
		store.recovery.Action = RecoveryUnknown
	} else {
		// Only the initial load may adopt an existing enrollment. A later
		// read can observe a new operation at exactly the same relay address.
		if pending := saved.PendingFor(store.request.URL); store.recovery.Action == RecoveryUnknown && pending.matches(store.request) {
			store.ownedID = pending.OperationID
		}
		store.observe(saved)
	}
	return saved, err
}

func (store *recoveryStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	rejected := false
	saved, err := store.Store.Update(ctx, func(current *Snapshot) error {
		store.observe(*current)
		creating := current.PendingFor(store.request.URL) == nil
		err := change(current)
		if pending := current.PendingFor(store.request.URL); err == nil && creating && pending != nil {
			store.ownedID = pending.OperationID
			store.recovery.OperationID = store.ownedID
		}
		rejected = err != nil
		return err
	})
	switch {
	case err == nil:
		store.observe(saved)
	case !rejected:
		// A storage error can occur after the durable commit point. Neither the
		// old checkpoint nor the proposed replacement is then safe to promise.
		store.recovery.Action = RecoveryUnknown
	}
	return saved, err
}

func (store *recoveryStore) observe(saved Snapshot) {
	store.isolated = saved.isolated
	pending := saved.PendingFor(store.request.URL)
	if pending == nil {
		store.recovery = Recovery{Action: RecoveryRestart, RelayURL: store.request.URL}
		return
	}
	store.recovery = Recovery{RelayURL: pending.RelayURL, OperationID: pending.OperationID}
	switch {
	case pending.OperationID != store.ownedID:
		store.recovery.Action = RecoveryBlocked
	case pending.validity(saved) != pairingCurrent:
		store.recovery.Action = RecoveryCancel
	default:
		store.recovery.Action = RecoveryContinue
	}
}
