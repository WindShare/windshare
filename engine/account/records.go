package account

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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

// Setup reads the store inside an update. It must enforce the same trust
// checks as a read before adopting or changing the existing identity.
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
	service.mu.Lock()
	defer service.mu.Unlock()
	record = service.withDenialLocked(record)
	changed := service.state == StorageError || !reflect.DeepEqual(service.record, record)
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
	return service.record, nil
}

// A rejected edit (for example a concurrent account switch) is not a failed
// write. Preserve the callback's error identity even with an injected Store.
func (service *Service) updateRecord(ctx context.Context, apply func(Record) (Record, error)) (Record, error) {
	var rejected bool
	record, err := service.config.Store.Update(ctx, func(current Record) (Record, error) {
		next, err := apply(current)
		rejected = err != nil
		return next, err
	})
	if err != nil && !rejected {
		return Record{}, storeFailure(errSaveState, err)
	}
	return record, err
}

func (service *Service) initialize(ctx context.Context) (Record, error) {
	return service.updateRecord(ctx, func(record Record) (Record, error) {
		if err := service.validateStoredRecord(record); err != nil {
			return Record{}, err
		}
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

func sameIdentity(a, b Record) bool {
	if a.Credential == nil || b.Credential == nil {
		return a.Credential == nil && b.Credential == nil && a.SetupSecret == b.SetupSecret
	}
	return a.Credential.ID == b.Credential.ID && a.Credential.Secret == b.Credential.Secret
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

// Only a verified issuance can confirm a change. A subsequent refusal can
// supersede the new ticket without undoing the password change that issued it.
func (purpose sessionPurpose) localFailure(err error) error {
	switch purpose {
	case sessionRegistration:
		return afterConfirmation(AccountIssued, err)
	case sessionLogin:
		return afterConfirmation(LoginAuthorized, err)
	case sessionPassword:
		return afterConfirmation(PasswordChanged, err)
	default:
		return err
	}
}

func (purpose sessionPurpose) invalidResponse(err error) error {
	// Registration retries reuse the setup secret. Repeating a password
	// change after an invalid response can overwrite a successful change.
	if purpose == sessionPassword {
		return mutationFailure(err)
	}
	return err
}

func (service *Service) install(ctx context.Context, previous Record, response session, purpose sessionPurpose) error {
	login := purpose == sessionLogin
	issued, generation, err := service.verifySession(previous, response, login)
	if err != nil {
		return purpose.invalidResponse(err)
	}
	if err := service.lockLocal(ctx); err != nil {
		return purpose.localFailure(storeFailure(errSaveState, err))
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
	record, err := service.updateRecord(ctx, func(current Record) (Record, error) {
		if !sameIdentity(current, previous) {
			return Record{}, ErrSuperseded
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
		return purpose.invalidResponse(generationErr)
	}
	if err != nil {
		if denied.Denial != "" {
			service.mu.Lock()
			service.adoptLocked(denied)
			service.mu.Unlock()
			service.transition(denied, Denied, denialFailure(denied.Denial), time.Time{})
			service.emitIssuanceSupersededByDenial(denied, denied.Denial)
		}
		return purpose.localFailure(err)
	}
	service.mu.Lock()
	if !service.currentGenerationLocked(record) {
		service.mu.Unlock()
		return purpose.invalidResponse(serviceauthority.ErrSignature)
	}
	if !login {
		if reason := service.memoryDenialLocked(previous, record); supersededByDenial(previous.Denial, reason) {
			service.mu.Unlock()
			service.transition(record, Denied, denialFailure(reason), time.Time{})
			service.emitIssuanceSupersededByDenial(record, reason)
			return purpose.localFailure(&fault{Kind: "denied", Reason: reason})
		}
	}
	service.issuedLocked(record)
	next := service.ticketRefreshAt(record, service.config.Now(), service.accountViews != 0)
	service.mu.Unlock()
	service.transition(record, Ready, Failure{}, next)
	service.emitTicketIssued(record, response.ExpiresAt, login)
	return nil
}

func (service *Service) emitIssuanceSupersededByDenial(record Record, reason string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"reason": diagnostics.Text(string(denialCode(reason)))}
	credentialFields(fields, record.Credential)
	service.emitDiagnostic("account_issuance_superseded_by_denial", fields)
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
	_, err := service.updateRecord(ctx, update)
	return err
}
