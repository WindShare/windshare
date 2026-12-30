package account

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

var ErrNotConfigured = errors.New("official account service is not configured")
var ErrSuperseded = errors.New("account changed while the operation was in progress")

type Service struct {
	config               Config
	ctx                  context.Context
	cancel               context.CancelFunc
	mu                   sync.Mutex
	operation            chan struct{}
	local                chan struct{}
	record               Record
	selection            SelectionState
	officialShares       map[*ShareAuthorization]struct{}
	accountViews         int
	unconfirmedShares    map[*ShareAuthorization]struct{}
	credentials          map[[16]byte]*credentialSession
	credentialDenials    map[[16]byte]string
	accountDenials       map[[16]byte]string
	state                State
	issue                Failure
	storageErr           error
	workflow             accountWorkflow
	deliveryExpiry       *time.Timer
	registrationPermille uint16
	retryAt              time.Time
	changed              chan struct{}
	wake                 chan struct{}
	workers              sync.WaitGroup
	nodes                *nodePolicyCache
	verifiedCertificate  string

	// Only the next refresh may reuse a read started by the preceding command.
	// The operation gate orders this handoff with intervening account changes.
	renewal *ticketLookup
}

func New(config Config) (*Service, error) {
	address, err := url.Parse(config.URL)
	if err != nil || address.Hostname() == "" || address.User != nil || address.RawQuery != "" ||
		address.Fragment != "" || strings.HasSuffix(address.Hostname(), ".workers.dev") ||
		address.Scheme != "https" && (address.Scheme != "http" || (address.Hostname() != "localhost" && !net.ParseIP(address.Hostname()).IsLoopback())) ||
		config.Root == [32]byte{} {
		return nil, errors.New("invalid official account authority")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Store == nil {
		config.Store = &MemoryStore{}
	}
	if config.Client == nil {
		config.Client = &http.Client{Transport: proxyroute.DefaultTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := &Service{
		selection: SelectionUnknown,
		operation: make(chan struct{}, 1),
		local:     make(chan struct{}, 1),
		config:    config,
		ctx:       ctx,
		cancel:    cancel,
		changed:   make(chan struct{}),
		wake:      make(chan struct{}, 1),
	}
	service.nodes = newNodePolicyCache(
		ctx,
		&service.workers,
		config.Client,
		config.Now,
		service.resolveOfficialNode,
		service.notify,
		config.Diagnostics,
	)
	cacheContext, cancelCache := context.WithTimeout(ctx, CacheLoadTimeout)
	record, err := service.load(cacheContext)
	cancelCache()
	service.mu.Lock()
	if err != nil {
		service.issue = DescribeFailure(err)
		if isLocalStoreError(err) {
			service.state, service.storageErr = StorageError, err
		} else {
			service.state = Unavailable
		}
	} else {
		service.adoptLocked(record)
	}
	service.mu.Unlock()
	service.workers.Go(service.run)
	return service, nil
}

func (service *Service) resolveOfficialNode(address string) (Node, bool) {
	if service.config.ResolveNode == nil {
		return Node{}, false
	}
	return service.config.ResolveNode(address)
}

func (service *Service) notify() {
	service.mu.Lock()
	service.notifyLocked()
	service.mu.Unlock()
}

func (service *Service) beginOperation(ctx context.Context) (*ticketLookup, error) {
	if err := acquire(ctx, service.operation); err != nil {
		return nil, err
	}
	renewal := service.renewal
	service.renewal = nil
	return renewal, nil
}

func (service *Service) lockOperation(ctx context.Context) error {
	renewal, err := service.beginOperation(ctx)
	if renewal != nil {
		renewal.cancel()
	}
	return err
}

// The local gate orders store reads and writes with their in-memory projections
// without making share creation wait for a remote account operation.
func (service *Service) lockLocal(ctx context.Context) error {
	err := acquire(ctx, service.local)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errLockTimeout, err)
	}
	return err
}

func acquire(ctx context.Context, gate chan<- struct{}) error {
	select {
	case gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ObserveAccount maintains the selected account for the lifetime of a visible view.
func (service *Service) ObserveAccount() func() {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.ctx.Err() != nil {
		return func() {}
	}
	service.accountViews++
	service.refreshDemandChangedLocked()
	return sync.OnceFunc(func() {
		service.mu.Lock()
		defer service.mu.Unlock()
		service.accountViews--
		service.refreshDemandChangedLocked()
	})
}

func (service *Service) Close() {
	if service == nil {
		return
	}
	service.mu.Lock()
	service.cancel()
	if service.deliveryExpiry != nil {
		service.deliveryExpiry.Stop()
		service.deliveryExpiry = nil
	}
	service.releaseVerificationLocked("closed")
	service.mu.Unlock()
	service.workers.Wait()
}

func (service *Service) notifyLocked() {
	close(service.changed)
	service.changed = make(chan struct{})
}

func (service *Service) Snapshot() (Snapshot, <-chan struct{}) {
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.config.Now()
	if service.selection == SelectionUnknown {
		return service.selectionSnapshotLocked(service.state, now), service.changed
	}
	var expires time.Time
	ticket, err := service.verifyTicket(service.record, now)
	if err == nil {
		expires = time.Unix(int64(ticket.ExpiresAt), 0).UTC()
	}
	// Cached authorization can age without a worker transition.
	state := service.state
	switch state {
	case Pending, Ready, RefreshRequired:
		switch {
		case service.record.Credential == nil:
			state = Pending
		case service.record.ownsTicket(ticket) && expires.After(now.Add(TicketMargin)):
			state = Ready
		default:
			state = RefreshRequired
		}
	}
	value := service.selectionSnapshotLocked(state, now)
	value.TicketExpires = expires
	return value, service.changed
}

func (service *Service) commitUnresolvedLocked() bool {
	return service.state == StorageError && service.issue.Storage.Kind == StorageCommitUnknown
}

// Recovery advice needs the current selection and live options. Observing a
// failure must never wake a subscriber or reverify a ticket.
func (service *Service) selectionSnapshotLocked(state State, now time.Time) Snapshot {
	if service.selection == SelectionUnknown {
		value := Snapshot{
			Selection: SelectionUnknown, State: state, Allowance: serviceauthority.AllowanceStale,
			Active: service.refreshDemandLocked().active(), RetryAt: service.retryAt,
			Failure: service.issue, StorageErr: service.storageErr,
		}
		value.Recovery = value.recovery(issuanceUnchecked, "")
		return value
	}
	var validUntil time.Time
	if service.record.Entitlement.Version > 0 && service.record.Entitlement.ValidUntil > 0 {
		validUntil = time.Unix(int64(service.record.Entitlement.ValidUntil), 0).UTC()
	}
	allowance := service.record.Entitlement.Allowance(now)
	var remainingBytes, remainingPrioritySeconds uint64
	var resetAt time.Time
	// Stale entitlements may belong to an elapsed UTC day whose reset time is already in the past.
	if allowance != serviceauthority.AllowanceStale {
		remainingBytes = service.record.Entitlement.RemainingBytes
		remainingPrioritySeconds = service.record.Entitlement.RemainingPrioritySeconds
		resetAt = service.record.Entitlement.ResetAt()
	}
	state, issue := service.registrationStatusLocked(state, now)
	value := Snapshot{Selection: service.selection, setup: service.record.registrationKey(), Active: service.refreshDemandLocked().active(), State: state, Allowance: allowance,
		RemainingBytes: remainingBytes, RemainingPrioritySeconds: remainingPrioritySeconds, ResetAt: resetAt,
		ValidUntil: validUntil, RetryAt: service.retryAt,
		RegistrationPermille: service.registrationPermille, Failure: issue, StorageErr: service.storageErr}
	if value.State == Denied && value.Failure.Code == FailureDenied {
		value.PolicyReason = service.record.Denial
	}
	value.delivery = verificationOf(service.record).deliveryKey()
	value.deliverySource = service.workflow.verification.source(value.delivery)
	// Email admission first returns an empty challenge. Only a delivered code has an ID.
	if proof := service.record.Registration; proof != nil && service.record.allowsRegistrationEmail() {
		value.EmailCodePending = proof.Challenge.HasEmailCode(now)
		if value.EmailCodePending {
			value.registrationCodeID = proof.Challenge.ID
			value.RegistrationCodeRevision = proof.Challenge.DeliveryRevision
		}
	}
	credential := service.record.Credential
	if credential != nil {
		value.Account = base64.RawURLEncoding.EncodeToString(credential.Account[:])
		value.Credential = base64.RawURLEncoding.EncodeToString(credential.ID[:])
		value.Username = cmp.Or(service.workflow.confirmedUsername, credential.Username)
		value.Profile = service.workflow.profile.visible(service.record.Profile)
		if value.State != Denied && value.State != StorageError {
			value.ProfileReview = service.workflow.profile.review
		}
		if pending := service.record.PendingEmail; pending.Challenge.HasEmailCode(now) && pending.Address != value.Profile.Email {
			value.PendingEmail = pending
		}
	}
	value.Recovery = value.recovery(service.workflow.issuance.state, service.record.Denial)
	return value
}

func (service *Service) transition(ctx context.Context, record Record, state State, issue Failure, retry time.Time) {
	service.mu.Lock()
	// A local read can replace the selection or the prompt while a request is
	// in flight. A late result belongs to the command, not the new prompt.
	stalePrompt := record.Credential == nil && (service.state != Registering || state == RegistrationPaused) &&
		!service.record.sameRegistrationStep(record)
	var superseded string
	switch {
	case !service.record.sameSessionSource(record):
		superseded = "selection_changed"
	case stalePrompt:
		superseded = "prompt_changed"
	case service.state == StorageError:
		superseded = "storage_error"
	}
	if superseded != "" {
		service.mu.Unlock()
		if service.config.Diagnostics.Enabled() {
			service.emitCommandEvent(ctx, "account_state_transition_superseded", diagnostics.Fields{
				"state":  diagnostics.Text(string(state)),
				"reason": diagnostics.Text(superseded),
			})
		}
		return
	}
	previous := service.state
	if reason := service.record.Denial; reason != "" {
		// A failed retry must not attach unrelated transport details to a
		// previous refusal. A fresh refusal can also carry a failed write.
		if state != Denied || issue.Code != denialCode(reason) {
			issue = denialFailure(reason)
		}
		if reason == denialCredentialRevoked {
			retry = time.Time{}
		}
		state = Denied
	} else if state == RegistrationPaused {
		service.workflow.mailPause = issue
		state, issue = service.cachedState(record)
		if service.config.Diagnostics.Enabled() {
			proof := service.record.registrationChallenge()
			service.emitCommandEvent(ctx, "account_registration_mail_paused", diagnostics.Fields{
				"delivery_revision": diagnostics.Uint(verificationOf(service.record).revision()),
				"can_verify":        diagnostics.Bool(proof.HasEmailCode(service.config.Now())),
				"intent":            diagnostics.Text(string(record.Registration.refreshIntent())),
			})
		}
	}
	service.state, service.issue, service.retryAt = state, issue, retry
	if state != Registering {
		service.registrationPermille = 0
	}
	service.notifyLocked()
	service.mu.Unlock()
	if previous != state {
		service.emitStateChanged(ctx, previous, state, issue, retry, record.Credential)
	}
}

func (service *Service) emitDiagnostic(name string, fields diagnostics.Fields) {
	service.config.Diagnostics.Emit(diagnostics.New(name, fields).At(service.config.Now()))
}

func (service *Service) emitStateChanged(ctx context.Context, from, to State, issue Failure, retry time.Time, credential *Credential) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"from": diagnostics.Text(string(from)),
		"to":   diagnostics.Text(string(to)),
	}
	issue.AddDiagnosticFields(fields)
	timestampField(fields, "retry_at", retry)
	credentialFields(fields, credential)
	service.emitCommandEvent(ctx, "account_state_changed", fields)
}

func (service *Service) emitTicketIssued(ctx context.Context, record Record, expiresAt uint64, login bool) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{
		"login":                      diagnostics.Bool(login),
		"entitlement_version":        diagnostics.Uint(record.Entitlement.Version),
		"entitlement_day":            diagnostics.Uint(record.Entitlement.Day),
		"remaining_bytes":            diagnostics.Uint(record.Entitlement.RemainingBytes),
		"remaining_priority_seconds": diagnostics.Uint(record.Entitlement.RemainingPrioritySeconds),
	}
	credentialFields(fields, record.Credential)
	if expiresAt > 0 {
		timestampField(fields, "expires_at", time.Unix(int64(expiresAt), 0))
	}
	if record.Entitlement.ValidUntil > 0 {
		timestampField(fields, "valid_until", time.Unix(int64(record.Entitlement.ValidUntil), 0))
	}
	fields["remote_outcome"] = diagnostics.Text(string(Confirmed))
	service.emitCommandEvent(ctx, "account_ticket_issued", fields)
}

func timestampField(fields diagnostics.Fields, key string, at time.Time) {
	if !at.IsZero() {
		fields[key] = diagnostics.Text(at.UTC().Format(time.RFC3339Nano))
	}
}

func credentialFields(fields diagnostics.Fields, credential *Credential) {
	if credential == nil {
		return
	}
	fields["account"] = diagnostics.Identity(credential.Account[:])
	fields["credential"] = diagnostics.Identity(credential.ID[:])
}
