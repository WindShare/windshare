package account

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

// ReloadSelection publishes the shared local selection to observers independently of authority operations.
func (service *Service) ReloadSelection(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, CacheLoadTimeout)
	defer cancel()
	_, err := service.syncSelection(ctx, service.load, nil)
	return err
}

func (service *Service) load(ctx context.Context) (Record, error) {
	record, err := service.config.Store.Load(ctx)
	if err != nil {
		return Record{}, storeFailure(errReadState, err)
	}
	if err := service.validateStoredRecord(record); err != nil {
		return Record{}, err
	}
	return record, nil
}

// Both loads and updates can discover another process's selection. Apply
// the same trust checks before adopting or changing it.
func (service *Service) validateStoredRecord(record Record) error {
	if record.Issuer != "" && record.Issuer != service.issuer() {
		return errIssuerMismatch
	}
	if record.Certificate == "" {
		return nil
	}
	service.mu.Lock()
	verified := service.verifiedCertificate == record.Certificate
	service.mu.Unlock()
	if verified {
		return nil
	}
	if _, err := serviceauthority.VerifyGeneration(record.Certificate, service.config.Root); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidState, err)
	}
	service.mu.Lock()
	service.verifiedCertificate = record.Certificate
	service.mu.Unlock()
	return nil
}

func (service *Service) issuer() string {
	return base64.RawURLEncoding.EncodeToString(service.config.Root[:])
}

// syncSelection publishes the stored identity and binds any waiting shares to
// the same snapshot. A read already in flight may predate a newly queued share.
func (service *Service) syncSelection(ctx context.Context, read func(context.Context) (Record, error), capture func(Record)) (Record, error) {
	if err := service.lockLocal(ctx); err != nil {
		return Record{}, err
	}
	defer func() { <-service.local }()

	service.mu.Lock()
	waiting := maps.Clone(service.unconfirmedShares)
	service.mu.Unlock()
	record, err := read(ctx)
	if err != nil {
		if isLocalStoreError(err) {
			service.mu.Lock()
			service.recordStorageErrorLocked(err)
			service.mu.Unlock()
		}
		return Record{}, err
	}
	return service.publishSelection(ctx, record, waiting, capture), nil
}

// The local gate orders publication with the read that produced it. Only an
// explicit read can bind shares that were queued before that read started.
func (service *Service) publishSelection(ctx context.Context, record Record, waiting map[*ShareAuthorization]struct{}, capture func(Record)) Record {
	service.mu.Lock()
	defer service.mu.Unlock()
	record = service.withDenialLocked(record)
	effective, retained := service.withVerificationLocked(record)
	if service.config.Diagnostics.Enabled() {
		service.emitVerificationMergeLocked(ctx, record, effective, retained)
	}
	changed := service.selection == SelectionUnknown || !reflect.DeepEqual(service.record, effective) ||
		service.workflow.verification.changed(record, retained)
	if changed {
		service.adoptLocked(record)
	}
	for share := range waiting {
		if share.attribution != attributionClosed {
			share.bindSelectionLocked(service.record)
			delete(service.unconfirmedShares, share)
			changed = true
		}
	}
	if capture != nil {
		capture(service.record)
	}
	if changed {
		service.notifyLocked()
	}
	return service.record
}

type recordChange string

const (
	setupIdentity      recordChange = "setup_identity"
	sessionChange      recordChange = "session"
	loginChange        recordChange = "login"
	verificationChange recordChange = "verification"
	profileChange      recordChange = "profile"
	denialChange       recordChange = "denial"
)

func (change recordChange) sameOwner(previous, current Record) bool {
	switch change {
	case loginChange:
		return previous.sameLoginSelection(current)
	case verificationChange:
		return previous.sameVerificationOwner(current)
	default:
		return previous.sameSessionSource(current)
	}
}

// A rejected edit (for example a concurrent account switch) is not a failed
// write. Preserve the callback's error identity even with an injected Store.
func (service *Service) updateRecord(ctx context.Context, change recordChange, apply func(Record) (Record, error)) (record Record, err error) {
	var rejected error
	var observed Record
	record, err = service.config.Store.Update(ctx, func(current Record) (Record, error) {
		if rejected = service.validateStoredRecord(current); rejected != nil {
			return Record{}, rejected
		}
		observed = current
		next, err := apply(current)
		rejected = err
		return next, err
	})
	if service.config.Diagnostics.Enabled() && (err != nil || traceOf(ctx).id != "") {
		fields := diagnostics.Fields{"change": diagnostics.Text(string(change))}
		if err == nil || writeApplied(err) {
			addVerificationCommit(fields, observed, record)
		}
		original := err
		defer func() { service.emitCommit(ctx, fields, rejected, original, err) }()
	}
	if errors.Is(rejected, ErrSuperseded) || errors.Is(rejected, errSetupChanged) {
		// The store can discard its return value on rejection. Publish the
		// observed record after the transaction, without a second disk read.
		return service.publishSelection(ctx, observed, nil, nil), rejected
	}
	if err == nil || rejected != nil {
		return record, err
	}
	return service.resolveWriteFailure(ctx, change, observed, record, err)
}

// A readback may find a newer profile, a different device or an untrusted
// record. Only the account layer can distinguish these cases safely.
func (service *Service) resolveWriteFailure(ctx context.Context, change recordChange, previous, current Record, err error) (Record, error) {
	write, ok := errors.AsType[*accountWriteError](err)
	if !ok {
		return Record{}, storeFailure(errSaveState, err)
	}
	if write.applied() {
		return current, err
	}
	if write.check == checkDifferent {
		if invalid := service.validateStoredRecord(current); invalid != nil {
			write.cause = errors.Join(write.cause, invalid)
			write.check = checkUnreadable
		} else {
			if !change.sameOwner(previous, current) {
				err = ErrSuperseded
			}
			return service.publishSelection(ctx, current, nil, nil), err
		}
	}
	if write.check == checkUnreadable {
		service.mu.Lock()
		service.recordStorageErrorLocked(err)
		service.mu.Unlock()
	}
	return Record{}, err
}

// A command may make several independent commits (e.g. setup, proof and
// issuance). Report each transaction at its boundary instead of inferring a
// write from the final error, which can also represent a failed initial read.
func (service *Service) emitCommit(ctx context.Context, fields diagnostics.Fields, rejected, original, err error) {
	failure := DescribeFailure(err)
	result := "committed"
	switch {
	case errors.Is(err, ErrSuperseded), errors.Is(rejected, errSetupChanged):
		result = "superseded"
	case rejected != nil:
		result = "rejected"
	case err != nil:
		result = failure.Storage.commitResult()
	}
	fields["local_commit"] = diagnostics.Text(result)
	if write, ok := errors.AsType[*accountWriteError](original); ok {
		fields["publication"] = diagnostics.Text(string(write.publication))
		fields["storage_cause"] = diagnostics.Text(string(storageKind(write)))
		if write.check != "" {
			fields["replacement_check"] = diagnostics.Text(string(write.check))
		}
	}
	failure.AddDiagnosticFields(fields)
	service.emitCommandEvent(ctx, "account_local_commit", fields)
}

func (service *Service) initialize(ctx context.Context) (Record, error) {
	return service.updateRecord(ctx, setupIdentity, func(record Record) (Record, error) {
		record.Issuer = service.issuer()
		if record.Credential == nil && record.SetupSecret == "" {
			var secret [32]byte
			if _, err := rand.Read(secret[:]); err != nil {
				return Record{}, err
			}
			record.SetupSecret = base64.RawURLEncoding.EncodeToString(secret[:])
		}
		return record, nil
	})
}

func (service *Service) validTicket(record Record) bool {
	_, valid := service.usableTicket(record, service.config.Now())
	return valid
}

func (service *Service) usableTicket(record Record, now time.Time) (serviceauthority.Ticket, bool) {
	if record.Credential == nil || record.Denial != "" {
		return serviceauthority.Ticket{}, false
	}
	ticket, err := service.verifyTicket(record, now.Add(TicketMargin))
	return ticket, err == nil && record.ownsTicket(ticket)
}

func (service *Service) verifyTicket(record Record, now time.Time) (serviceauthority.Ticket, error) {
	generation, err := serviceauthority.VerifyGeneration(record.Certificate, service.config.Root)
	if err != nil {
		return serviceauthority.Ticket{}, err
	}
	return serviceauthority.VerifyTicket(record.Ticket, generation, now)
}

func (record Record) ownsTicket(ticket serviceauthority.Ticket) bool {
	return record.Credential != nil && ticket.Account == record.Credential.Account && ticket.Credential == record.Credential.ID
}

func (record Record) sameAccount(other Record) bool {
	return record.Credential != nil && other.Credential != nil && record.Credential.Account == other.Credential.Account
}

func (record Record) sameDevice(other Record) bool {
	return record.sameAccount(other) && record.Credential.ID == other.Credential.ID &&
		record.Credential.Secret == other.Credential.Secret
}

// Usernames have no profile revision. Only a change to this device or its
// stored name can supersede a confirmed rename on a local reload.
func (record Record) sameStoredLogin(other Record) bool {
	return record.sameDevice(other) && record.Credential.Username == other.Credential.Username
}

func (record Record) sameSetup(other Record) bool {
	return record.Credential == nil && other.Credential == nil && record.SetupSecret == other.SetupSecret
}

// Registration and renewal results belong to the exact source of the request.
// Setup initialization changes that source even while the device stays signed out.
func (record Record) sameSessionSource(other Record) bool {
	return record.sameSetup(other) || record.sameDevice(other)
}

// Background setup cannot sign in a device until a credential is installed.
// Keep login commits compatible with an uncredentialed setup that started concurrently.
func (record Record) sameLoginSelection(other Record) bool {
	return record.Credential == nil && other.Credential == nil || record.sameDevice(other)
}

func issuedSecret(previous Record, secret string, login bool) (string, error) {
	expected := previous.SetupSecret
	if previous.Credential != nil {
		expected = previous.Credential.Secret
	}
	if secret == "" {
		secret = expected
	}
	if !login && secret != expected {
		return "", serviceauthority.ErrSignature
	}
	if raw, err := serviceauthority.DecodeBase64(secret, 32); err != nil || len(raw) != 32 {
		return "", serviceauthority.ErrFormat
	}
	return secret, nil
}

func (service *Service) checkGeneration(certificate string, next serviceauthority.Generation) error {
	if certificate == "" {
		return nil
	}
	cached, err := serviceauthority.VerifyGeneration(certificate, service.config.Root)
	if err != nil {
		return err
	}
	return serviceauthority.Compare(cached, next)
}

func (service *Service) verifySession(previous Record, response session, login bool) (Record, serviceauthority.Generation, error) {
	generation, err := serviceauthority.VerifyGeneration(response.Certificate, service.config.Root)
	if err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	ticket, err := serviceauthority.VerifyTicket(response.Ticket, generation, service.config.Now())
	if err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	if ticket.Account != response.Account || ticket.Credential != response.Credential ||
		ticket.Entitlement != response.Entitlement || ticket.ExpiresAt != response.ExpiresAt {
		return Record{}, serviceauthority.Generation{}, serviceauthority.ErrSignature
	}
	if !login && previous.Credential != nil &&
		(ticket.Account != previous.Credential.Account || ticket.Credential != previous.Credential.ID) {
		return Record{}, serviceauthority.Generation{}, serviceauthority.ErrSignature
	}
	secret, err := issuedSecret(previous, response.Secret, login)
	if err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	record := Record{
		Issuer:      service.issuer(),
		Credential:  &Credential{Account: response.Account, ID: response.Credential, Secret: secret, Username: response.Username},
		Certificate: response.Certificate,
		Ticket:      response.Ticket,
		Entitlement: response.Entitlement,
		Profile:     response.Profile,
	}
	return record, generation, nil
}

type sessionPurpose uint8

const (
	sessionRefresh sessionPurpose = iota
	sessionRegistration
	sessionLogin
	sessionPassword
)

func (purpose sessionPurpose) checkSelection(previous, current Record) error {
	switch purpose {
	case sessionLogin:
		if previous.sameLoginSelection(current) {
			return nil
		}
	case sessionRegistration:
		if !previous.sameSetup(current) {
			return ErrSuperseded
		}
		// A successful response belongs to this setup, but cannot silently
		// replace a mailbox another process started verifying in the meantime.
		if current.registrationChallenge().IsDelivery() && !previous.sameRegistrationStep(current) {
			return errSetupChanged
		}
		return nil
	case sessionRefresh, sessionPassword:
		if previous.sameDevice(current) {
			return nil
		}
	}
	return ErrSuperseded
}

func (service *Service) install(ctx context.Context, previous Record, response session, purpose sessionPurpose) error {
	login := purpose == sessionLogin
	issued, generation, err := service.verifySession(previous, response, login)
	if err != nil {
		return Unconfirmed.failure(err)
	}
	if err := service.lockLocal(ctx); err != nil {
		return Confirmed.failure(storeFailure(errSaveState, err))
	}
	defer func() { <-service.local }()
	var memoryReason string
	if !login {
		service.mu.Lock()
		memoryReason = service.memoryDenialLocked(previous, issued)
		service.mu.Unlock()
	}
	var denied Record
	var generationErr error
	change := sessionChange
	if login {
		change = loginChange
	}
	record, err := service.updateRecord(ctx, change, func(current Record) (Record, error) {
		current = service.withVerification(current)
		if err := purpose.checkSelection(previous, current); err != nil {
			return Record{}, err
		}
		if !login {
			if reason, blocked := deniedIssuance(previous.Denial, current.Denial, memoryReason); blocked {
				denied = current
				denied.Denial = reason
				return Record{}, &fault{Kind: "denied", Reason: reason}
			}
		}
		if generationErr = service.checkGeneration(current.Certificate, generation); generationErr != nil {
			return Record{}, generationErr
		}
		next := cloneRecord(issued)
		next.mergeIssuance(current)
		return next, nil
	})
	if generationErr != nil {
		return Unconfirmed.failure(generationErr)
	}
	if err != nil && !writeApplied(err) {
		// The store reads the selection again under its write lock. If that
		// read failed, the pre-login account may already have been replaced.
		// Only a definite pre-replacement failure preserves the old selection.
		if login && (errors.Is(err, ErrUnreadableState) || errors.Is(err, ErrInvalidState) || errors.Is(err, errReadState)) {
			service.mu.Lock()
			service.recordStorageErrorLocked(err)
			service.mu.Unlock()
		}
		// Concurrent registration with the same setup secret can return
		// the very credential already committed by another process.
		if errors.Is(err, ErrSuperseded) && purpose == sessionRegistration &&
			record.sameDevice(issued) && service.validTicket(record) {
			return nil
		}
		if denied.Denial != "" {
			service.mu.Lock()
			service.adoptLocked(denied)
			service.mu.Unlock()
			service.transition(ctx, denied, Denied, denialFailure(denied.Denial), time.Time{})
			service.emitIssuanceSupersededByDenial(ctx, denied, denied.Denial)
		}
		return Confirmed.failure(err)
	}
	service.mu.Lock()
	if !service.currentGenerationLocked(record) {
		service.mu.Unlock()
		return Unconfirmed.failure(serviceauthority.ErrSignature)
	}
	if !login {
		if reason := service.memoryDenialLocked(previous, record); supersededByDenial(previous.Denial, reason) {
			service.mu.Unlock()
			service.transition(ctx, record, Denied, denialFailure(reason), time.Time{})
			service.emitIssuanceSupersededByDenial(ctx, record, reason)
			return Confirmed.failure(&fault{Kind: "denied", Reason: reason})
		}
	}
	service.issuedLocked(record)
	next := service.ticketRefreshAt(record, service.config.Now(), service.accountViews != 0)
	service.mu.Unlock()
	service.transition(ctx, record, Ready, Failure{}, next)
	service.emitTicketIssued(ctx, record, response.ExpiresAt, login)
	return Confirmed.failure(err)
}

func (service *Service) emitIssuanceSupersededByDenial(ctx context.Context, record Record, reason string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"reason": diagnostics.Text(string(denialCode(reason)))}
	credentialFields(fields, record.Credential)
	service.emitCommandEvent(ctx, "account_issuance_superseded_by_denial", fields)
}

func (service *Service) applyDenial(ctx context.Context, record Record, refusal *fault) error {
	reason := refusal.Reason
	storeErr := service.recordDenial(ctx, record, reason, func(current Record) (Record, error) {
		if !current.sameSessionSource(record) {
			return Record{}, ErrSuperseded
		}
		// An older response cannot downgrade another process's permanent refusal.
		if current.Denial != denialCredentialRevoked {
			current.Denial = reason
		}
		return current, nil
	})
	result := errors.Join(Rejected.failure(refusal), storeErr)
	issue := DescribeFailure(result)
	if !issue.SelectionChanged {
		var retry time.Time
		if record.Credential != nil && reason != denialCredentialRevoked {
			retry = service.config.Now().Add(MaximumRetry)
		}
		service.transition(ctx, record, Denied, issue, retry)
	}
	service.emitDenial(ctx, record, issue, storeErr == nil)
	return result
}

func (service *Service) emitDenial(ctx context.Context, record Record, refusal Failure, persisted bool) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"persisted":    diagnostics.Bool(persisted),
		"registration": diagnostics.Bool(record.Credential == nil),
	}
	credentialFields(fields, record.Credential)
	refusal.AddDiagnosticFields(fields)
	// A concurrent revocation can outrank this refusal. Use the same live
	// recovery as the clients, scoped to the request's original device or setup.
	service.mu.Lock()
	if refusal.SelectionChanged || !record.sameSessionSource(service.record) {
		fields["selection_changed"] = diagnostics.Bool(true)
	} else {
		current := service.selectionSnapshotLocked(service.state, service.config.Now())
		if current.Failure.Code != "" {
			fields["effective_error_code"] = diagnostics.Text(string(current.Failure.Code))
		}
		if current.Recovery != "" {
			fields["effective_recovery"] = diagnostics.Text(string(current.Recovery))
		}
	}
	service.mu.Unlock()
	service.emitCommandEvent(ctx, "account_authority_denied", fields)
}

// recordDenial serializes denial persistence with local store projections while
// guaranteeing that an explicit refusal is remembered in memory even if the
// context expires before acquiring the local gate or writing to the store.
func (service *Service) recordDenial(ctx context.Context, record Record, reason string, update func(Record) (Record, error)) error {
	if err := service.lockLocal(ctx); err != nil {
		service.mu.Lock()
		service.rememberDenialLocked(record, reason)
		service.mu.Unlock()
		return storeFailure(errSaveState, err)
	}
	defer func() { <-service.local }()
	service.mu.Lock()
	service.rememberDenialLocked(record, reason)
	service.mu.Unlock()
	current, err := service.updateRecord(ctx, denialChange, update)
	if err == nil || writeApplied(err) {
		service.publishSelection(ctx, current, nil, nil)
	}
	return err
}
