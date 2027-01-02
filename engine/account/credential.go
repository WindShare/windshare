package account

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/account/internal/pickup"
)

type credentialSession struct {
	record     Record
	references uint32
	refreshing bool
	retry      time.Duration
	ctx        context.Context
	cancel     context.CancelFunc
}

func (service *Service) retainCredentialLocked(record Record) *credentialSession {
	if record.Credential == nil {
		return nil
	}
	if service.credentials == nil {
		service.credentials = make(map[[16]byte]*credentialSession)
	}
	id := record.Credential.ID
	current := service.credentials[id]
	if current == nil {
		ctx, cancel := context.WithCancel(service.ctx)
		current = &credentialSession{
			record: cloneRecord(service.withDenialLocked(record)),
			ctx:    ctx,
			cancel: cancel,
		}
		service.credentials[id] = current
	}
	current.references++
	return current
}

func (share *ShareAuthorization) releaseCredentialLocked() {
	current := share.credential
	if current == nil {
		return
	}
	share.credential = nil
	current.references--
	if current.references == 0 {
		if current.cancel != nil {
			current.cancel()
		}
		delete(share.service.credentials, current.record.Credential.ID)
	}
}

func (service *Service) currentGenerationLocked(record Record) bool {
	if service.record.Certificate == "" {
		return true
	}
	latest, err := serviceauthority.VerifyGeneration(service.record.Certificate, service.config.Root)
	if err != nil {
		return false
	}
	candidate, err := serviceauthority.VerifyGeneration(record.Certificate, service.config.Root)
	return err == nil && serviceauthority.Compare(latest, candidate) == nil
}

func (service *Service) refreshCredentialLocked(current *credentialSession) {
	if current == nil || current.refreshing || current.references == 0 || service.ctx.Err() != nil {
		return
	}
	current.refreshing = true
	previous := cloneRecord(current.record)
	ctx := current.ctx
	if ctx == nil {
		ctx = service.ctx
	}
	service.workers.Go(func() {
		service.runCredentialRefresh(ctx, current, previous)
	})
}

func (service *Service) runCredentialRefresh(ctx context.Context, current *credentialSession, previous Record) {
	delay := service.executeCredentialRefresh(ctx, current, previous)
	if delay <= 0 {
		return
	}
	// Hold refreshing across the backoff window and signal on expiry so waiting
	// shares re-enter authorization without spinning or stalling indefinitely.
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	service.mu.Lock()
	current.refreshing = false
	if current.references > 0 && ctx.Err() == nil {
		service.notifyLocked()
	}
	service.mu.Unlock()
}

func (service *Service) executeCredentialRefresh(ctx context.Context, current *credentialSession, previous Record) time.Duration {
	record, generation, err := service.refreshRetained(ctx, previous)
	if err == nil {
		err = service.lockLocal(ctx)
		if err == nil {
			defer func() { <-service.local }()
			record, err = service.persistRetained(ctx, previous, record, generation)
		}
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.applyCredentialRefreshLocked(current, previous, record, err)
}

func (service *Service) applyCredentialRefreshLocked(current *credentialSession, previous, record Record, err error) time.Duration {
	if err == nil && !service.currentGenerationLocked(record) {
		err = serviceauthority.ErrSignature
	}
	if err == nil {
		if reason := service.memoryDenialLocked(previous, record); supersededByDenial(previous.Denial, reason) {
			service.emitIssuanceSupersededByDenial(service.ctx, record, reason)
			err = &fault{Kind: "denied", Reason: reason}
		}
	}
	if err == nil {
		service.clearIssuedDenialLocked(record)
		service.record.Certificate = record.Certificate
		if service.record.sameDevice(record) {
			service.adoptLocked(record)
		}
		current.record = service.withDenialLocked(record)
		if current.record.Denial != "" || service.validTicket(current.record) {
			current.refreshing = false
			current.retry = 0
			service.emitRetainedCredentialRefreshed(current.record)
			service.notifyLocked()
			return 0
		}
	} else if failure, ok := errors.AsType[*fault](err); ok && failure.Kind == "denied" {
		service.rememberDenialLocked(current.record, failure.Reason)
		current.refreshing = false
		current.retry = 0
		service.emitRetainedCredentialDenied(current.record.Credential, failure.Reason)
		return 0
	}
	if current.references == 0 || service.ctx.Err() != nil || current.record.Denial != "" ||
		service.validTicket(current.record) && service.currentGenerationLocked(current.record) {
		current.refreshing = false
		current.retry = 0
		return 0
	}
	delay := current.nextRetryDelay(err)
	service.emitRetainedCredentialBackoff(current.record.Credential, delay, err)
	return delay
}

func (service *Service) emitRetainedCredentialRefreshed(record Record) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"entitlement_version":        diagnostics.Uint(record.Entitlement.Version),
		"remaining_bytes":            diagnostics.Uint(record.Entitlement.RemainingBytes),
		"remaining_priority_seconds": diagnostics.Uint(record.Entitlement.RemainingPrioritySeconds),
	}
	credentialFields(fields, record.Credential)
	if record.Entitlement.ValidUntil > 0 {
		timestampField(fields, "valid_until", time.Unix(int64(record.Entitlement.ValidUntil), 0))
	}
	service.emitDiagnostic("account_retained_credential_refreshed", fields)
}

func (service *Service) emitRetainedCredentialDenied(credential *Credential, reason string) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"reason": diagnostics.Text(string(denialCode(reason)))}
	credentialFields(fields, credential)
	service.emitDiagnostic("account_retained_credential_denied", fields)
}

func (service *Service) emitRetainedCredentialBackoff(credential *Credential, delay time.Duration, err error) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"retry_in_ms": diagnostics.Millis(delay)}
	credentialFields(fields, credential)
	if err != nil {
		DescribeFailure(err).AddDiagnosticFields(fields)
	}
	service.emitDiagnostic("account_retained_credential_refresh_backoff", fields)
}

func (current *credentialSession) nextRetryDelay(err error) time.Duration {
	delay := max(current.retry, MinimumRetry)
	current.retry = min(delay*2, MaximumRetry)
	return rateLimitDelay(delay, err)
}

// Renew a retained credential in place so an older share cannot perturb the
// active account's state machine or emit selection transitions.
func (service *Service) refreshRetained(ctx context.Context, previous Record) (Record, serviceauthority.Generation, error) {
	if previous.Credential == nil {
		return Record{}, serviceauthority.Generation{}, serviceauthority.ErrFormat
	}
	var result session
	if err := service.call(ctx, ticketPath, previous.Credential.Secret, struct{}{}, &result); err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	record, generation, err := service.verifySession(previous, result, false)
	if err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	if err := service.checkGeneration(previous.Certificate, generation); err != nil {
		return Record{}, serviceauthority.Generation{}, err
	}
	record.mergeIssuance(previous)
	return record, generation, nil
}

func (service *Service) persistRetained(ctx context.Context, previous, record Record, generation serviceauthority.Generation) (Record, error) {
	service.mu.Lock()
	memoryReason := service.memoryDenialLocked(previous, record)
	service.mu.Unlock()
	var supersededReason string
	// Every live publication shares the issuer's rollback barrier, while the
	// selected login remains independent from credentials retained by old shares.
	_, err := service.updateRecord(ctx, sessionChange, func(selected Record) (Record, error) {
		if err := service.checkGeneration(selected.Certificate, generation); err != nil {
			return Record{}, err
		}
		if selected.sameDevice(record) {
			if reason, blocked := deniedIssuance(previous.Denial, selected.Denial, memoryReason); blocked {
				supersededReason = reason
				return Record{}, &fault{Kind: "denied", Reason: reason}
			}
			record.mergeIssuance(service.withVerification(selected))
			return record, nil
		}
		if supersededByDenial(previous.Denial, memoryReason) {
			supersededReason = memoryReason
			return Record{}, &fault{Kind: "denied", Reason: memoryReason}
		}
		if selected.Credential != nil && selected.Credential.Account == record.Credential.Account && selected.Denial == denialAccountBlocked {
			if previous.Denial != denialAccountBlocked {
				supersededReason = selected.Denial
				return Record{}, &fault{Kind: "denied", Reason: selected.Denial}
			}
			selected.Denial = ""
		}
		selected.Certificate = record.Certificate
		return selected, nil
	})
	if writeApplied(err) {
		// The current process can renew the retained share immediately.
		return record, nil
	}
	if supersededReason != "" {
		service.emitIssuanceSupersededByDenial(service.ctx, record, supersededReason)
	}
	return record, err
}

const pairingTicketPath = "/v1/accounts/pairing-ticket"

var errPickupBackoff = errors.New("account pickup authorization retry deferred")
var ErrPickupDenied = errors.New("account pickup authorization denied")

// A pickup follows the selected device, even when the share was published
// anonymously or through a private relay. It never retains a previous login.
type PickupSession struct {
	service    *Service
	credential Credential
	ctx        context.Context
	cancel     context.CancelFunc
	gate       chan struct{}
	// Only active offers enter the gate. There is no background refresh timer.
	cache   pickup.Cache
	checked time.Time
	retry   time.Time
}

func (*PickupSession) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, "[pickup session]") }

func (service *Service) pickupAllowedLocked() bool {
	return service.ctx.Err() == nil && service.selection == Selected && service.record.Credential != nil &&
		service.record.Denial == "" && service.state != StorageError && service.state != Denied
}

func (service *Service) invalidatePickupLocked() {
	p := service.pickup
	if p == nil {
		return
	}
	if !service.pickupAllowedLocked() || !service.record.sameDevice(Record{Credential: &p.credential}) {
		p.cancel()
		service.pickup = nil
	}
}

// Pickup is a local preflight. The caller can leave an existing single-use
// offer untouched while sign-in is pending or cancelled.
func (service *Service) Pickup() *PickupSession {
	if service == nil {
		return nil
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if !service.pickupAllowedLocked() {
		return nil
	}
	if service.pickup == nil {
		ctx, cancel := context.WithCancel(service.ctx)
		service.pickup = &PickupSession{service: service, credential: *service.record.Credential,
			ctx: ctx, cancel: cancel, gate: make(chan struct{}, 1),
			cache: pickup.New(service.config.Root, service.record.Credential.Account, service.record.Credential.ID)}
	}
	return service.pickup
}

func (p *PickupSession) Done() <-chan struct{} { return p.ctx.Done() }

func (p *PickupSession) selection() (string, error) {
	s := p.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pickup != p || p.ctx.Err() != nil {
		return "", ErrPickupDenied
	}
	return s.record.Certificate, nil
}

// Ticket coalesces renewal across shares. A stale socket can invalidate
// exactly the presentation it used, never a sibling's newer ticket.
func (p *PickupSession) Ticket(parent context.Context, rejected string) (string, error) {
	select {
	case <-parent.Done():
		return "", parent.Err()
	case <-p.Done():
		return "", ErrPickupDenied
	case p.gate <- struct{}{}:
	}
	defer func() { <-p.gate }()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	s := p.service
	now := s.config.Now()
	// CLI and desktop can change the same local selection independently.
	if p.checked.IsZero() || now.Sub(p.checked) >= PollInterval {
		if err := s.ReloadSelection(ctx); err != nil {
			return "", err
		}
		p.checked = now
	}
	certificate, err := p.selection()
	if err != nil {
		return "", err
	}
	p.cache.Reject(rejected)
	if cached := p.cache.Current(now.Add(TicketMargin), certificate); cached != "" {
		return cached, nil
	}
	if now.Before(p.retry) {
		if cached := p.cache.Current(now, certificate); cached != "" {
			return cached, nil
		}
		return "", errPickupBackoff
	}
	var response pickup.Response
	err = s.call(ctx, pairingTicketPath, p.credential.Secret, struct{}{}, &response)
	certificate, selectionErr := p.selection()
	if selectionErr != nil {
		return "", selectionErr
	}
	if err != nil {
		return p.issueFailure(ctx, certificate, err)
	}
	bearer, err := p.cache.Install(s.config.Now(), certificate, response)
	if err != nil {
		return "", err
	}
	p.retry = time.Time{}
	s.emitDiagnostic("pickup_ticket_issued", diagnostics.Fields{
		"generation":          diagnostics.Uint(p.cache.Generation()),
		"generation_mismatch": diagnostics.Bool(rejected != ""),
	})
	return bearer, nil
}

func (p *PickupSession) issueFailure(ctx context.Context, certificate string, err error) (string, error) {
	s := p.service
	if authorityDenial(err) != nil {
		s.mu.Lock()
		if s.pickup == p {
			p.cancel()
			s.pickup = nil
		}
		s.mu.Unlock()
		return "", ErrPickupDenied
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	now := s.config.Now()
	p.retry = now.Add(rateLimitDelay(PollInterval, err))
	s.emitDiagnostic("pickup_ticket_retry", diagnostics.Fields{"generation": diagnostics.Uint(p.cache.Generation())})
	if cached := p.cache.Current(now, certificate); cached != "" {
		return cached, nil
	}
	return "", err
}
