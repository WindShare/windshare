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

// AllowsCleanup applies only to a receipt acquired by the caller. A revocation
// retry still needs its receipt after the local pairing has been retired, and
// uncertain storage or admission failures preserve cleanup eligibility for any
// non-empty receipt already acquired while remaining a no-op without a receipt.
func (action RecoveryAction) AllowsCleanup() bool {
	switch action {
	case RecoveryRestart, RecoveryBlocked, RecoveryReplace:
		return false
	default:
		return true
	}
}

type Recovery struct {
	Action          RecoveryAction
	RelayURL        string
	SettingsChanged bool
	PairingReceipt
	revision pairingRevision
}

// KeyReplacement binds a choice to the exact acquisition and relay revision
// shown to the user. A failed switch can retain existing cleanup rights, but
// cannot create them.
type KeyReplacement struct {
	target   PairingReceipt
	source   RecoveryAction
	revision pairingRevision
}

func (r Recovery) Replacement() KeyReplacement {
	if r.OperationID == "" {
		return KeyReplacement{}
	}
	switch r.Action {
	case RecoveryContinue, RecoveryReplace:
		return KeyReplacement{target: r.PairingReceipt, source: r.Action, revision: r.revision}
	default:
		return KeyReplacement{}
	}
}

func (k KeyReplacement) Target() PairingReceipt { return k.target }

func (k KeyReplacement) OwnedReceipt() PairingReceipt {
	if k.source == RecoveryContinue {
		return k.target
	}
	return PairingReceipt{}
}

// expectedRevision returns the relay revision the caller confirmed against.
// A zero revision falls back to the pairing's baseline so callers that only
// hold an acquisition receipt still require an unchanged profile.
func (k KeyReplacement) expectedRevision(pending *PendingSetup) pairingRevision {
	if k.revision.profile != "" {
		return k.revision
	}
	return pending.RelayRevision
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
	url      string
	recovery Recovery
	validity pairingValidity
	isolated []RecordIssue
}

func (store *recoveryStore) Load() (Snapshot, error) {
	saved, err := store.Store.Load()
	if err != nil {
		store.recovery.Action = RecoveryUnknown
	} else {
		store.observe(saved)
	}
	return saved, err
}

func (store *recoveryStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	rejected := false
	saved, err := store.Store.Update(ctx, func(current *Snapshot) error {
		store.observe(*current)
		err := change(current)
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
	pending := saved.PendingFor(store.url)
	if pending == nil {
		store.validity = pairingCurrent
		store.recovery = Recovery{Action: RecoveryRestart, RelayURL: store.url}
		return
	}
	store.validity = pending.validity(saved)
	store.recovery = Recovery{
		RelayURL:        pending.RelayURL,
		SettingsChanged: store.validity == profileConflict,
		PairingReceipt:  pending.receipt(),
		Action:          RecoveryContinue,
		revision:        saved.relayRevision(pending.RelayURL),
	}
	if store.validity != pairingCurrent {
		store.recovery.Action = RecoveryCancel
	}
}

// Only enrollment can acquire a pairing. Observing a newer acquisition during
// a transaction must never transfer its cancellation or replacement rights.
func (store *recoveryStore) outcome(acquired PairingReceipt, replacement KeyReplacement) Recovery {
	r := store.recovery
	if r.Action != RecoveryContinue && r.Action != RecoveryCancel {
		return r
	}
	switch {
	case replacement.target.OperationID != "" && r.PairingReceipt != replacement.target:
		r.Action = RecoveryBlocked
	case replacement.source == RecoveryReplace && store.validity != invalidatedByImport &&
		replacement.revision.profile != "" && r.revision == replacement.revision:
		r.Action = RecoveryReplace
	case r.OperationID != acquired.OperationID:
		r.Action = RecoveryBlocked
	default:
		// Concurrent browser attempts can still advance the same enrollment.
		// Keep the receipt from this run even if a newer attempt wrote the phase.
		r.PairingReceipt = acquired
	}
	return r
}
