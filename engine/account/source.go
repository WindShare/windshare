package account

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

type shareAttribution uint8

const (
	attributionPending shareAttribution = iota
	attributionAnonymous
	attributionAccount
	attributionClosed
)

func (state shareAttribution) public() serviceauthority.ShareAttribution {
	switch state {
	case attributionAnonymous:
		return serviceauthority.ShareAttributionAnonymous
	case attributionAccount:
		return serviceauthority.ShareAttributionAccount
	case attributionClosed:
		return serviceauthority.ShareAttributionClosed
	default:
		return serviceauthority.ShareAttributionPending
	}
}

type attributionReservation struct {
	identity           shareAttribution
	inFlight           int
	retainedCredential bool
}

// ShareAuthorization owns the identity shared by all official relay registrations
// in one share. Account selection and attribution must commit under the same lock.
type ShareAuthorization struct {
	service           *Service
	anonymousMu       sync.Mutex
	attribution       shareAttribution
	attributed        chan struct{}
	reservation       *attributionReservation
	credential        *credentialSession
	nodes             map[string]struct{}
	anonymousRejected map[string]struct{}
	selectionErr      *admissionFailure
	loading           chan struct{}
}

// NewAnonymousShareAuthorization lets directory-only networks register without a
// ticket. An official route might never dial, so attribution still starts pending.
func NewAnonymousShareAuthorization() *ShareAuthorization {
	return &ShareAuthorization{}
}

func (share *ShareAuthorization) mutex() *sync.Mutex {
	if share.service != nil {
		return &share.service.mu
	}
	return &share.anonymousMu
}

// NewShareAuthorization binds the selected local credential before any official
// relay attempts registration. Setup and ticket renewal can finish in the background.
func (service *Service) NewShareAuthorization(ctx context.Context) *ShareAuthorization {
	share := &ShareAuthorization{service: service}
	share.loadSelection(ctx)
	return share
}

// PrepareShareAuthorization lets independent routes register while the local
// account store resolves. Every official route waits on the same selection.
func (service *Service) PrepareShareAuthorization(ctx context.Context) *ShareAuthorization {
	service.mu.Lock()
	defer service.mu.Unlock()
	// Check service lifetime and register the worker under mu so Close cannot
	// reach workers.Wait concurrently with workers.Go.
	if service.ctx.Err() != nil {
		return &ShareAuthorization{service: service, attribution: attributionClosed}
	}
	share := &ShareAuthorization{service: service, loading: make(chan struct{})}
	service.workers.Go(func() {
		share.loadSelection(ctx)
		service.mu.Lock()
		close(share.loading)
		share.loading = nil
		service.mu.Unlock()
	})
	return share
}

func (share *ShareAuthorization) loadSelection(ctx context.Context) {
	service := share.service
	bounded, cancel := context.WithTimeout(ctx, CacheLoadTimeout)
	defer cancel()
	stop := context.AfterFunc(service.ctx, cancel)
	defer stop()
	if service.ctx.Err() != nil {
		service.mu.Lock()
		share.closeLocked()
		service.mu.Unlock()
		return
	}
	_, err := service.syncSelection(bounded, service.load, share.bindSelectionLocked)
	if err == nil {
		return
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.ctx.Err() != nil {
		share.closeLocked()
		return
	}
	if share.attribution == attributionClosed {
		return
	}
	share.selectionErr = &admissionFailure{Failure: DescribeFailure(err), cause: err}
	if service.unconfirmedShares == nil {
		service.unconfirmedShares = make(map[*ShareAuthorization]struct{})
	}
	service.unconfirmedShares[share] = struct{}{}
}

func (share *ShareAuthorization) bindSelectionLocked(record Record) {
	if share.attribution == attributionClosed {
		return
	}
	if share.service.ctx.Err() != nil {
		share.closeLocked()
		return
	}
	share.credential = share.service.retainCredentialLocked(record)
	share.selectionErr = nil
}

// Attribution only settles once. A dedicated signal keeps unrelated credential
// refreshes out of the share's lifetime and avoids callbacks under Service.mu.
func (share *ShareAuthorization) Attribution() (serviceauthority.ShareAttribution, <-chan struct{}) {
	if share == nil {
		return 0, nil
	}
	mu := share.mutex()
	mu.Lock()
	defer mu.Unlock()
	if share.attribution == attributionPending && share.attributed == nil {
		share.attributed = make(chan struct{})
	}
	return share.attribution.public(), share.attributed
}

func (share *ShareAuthorization) settleAttributionLocked(identity shareAttribution) {
	share.attribution = identity
	if share.attributed != nil {
		close(share.attributed)
		share.attributed = nil
	}
}

func (share *ShareAuthorization) Close() {
	if share == nil {
		return
	}
	mu := share.mutex()
	mu.Lock()
	defer mu.Unlock()
	share.closeLocked()
}

func (share *ShareAuthorization) closeLocked() {
	if share.attribution == attributionClosed {
		return
	}
	share.settleAttributionLocked(attributionClosed)
	share.reservation = nil
	clear(share.anonymousRejected)
	service := share.service
	if service == nil {
		return
	}
	delete(service.unconfirmedShares, share)
	delete(service.officialShares, share)
	share.releaseNodesLocked()
	share.releaseCredentialLocked()
	service.refreshDemandChangedLocked()
}

type Source struct {
	share   *ShareAuthorization
	address string
	// discover is true for sources returned by ShareAuthorization.Source,
	// enabling on-demand node policy polling while attribution is pending.
	discover bool
}

func (share *ShareAuthorization) Source(address string) *Source {
	if share.service != nil {
		share.beginOfficialUse()
	}
	return &Source{share: share, address: address, discover: true}
}

func (share *ShareAuthorization) retainNodeLocked(address string) {
	service := share.service
	if share.attribution != attributionPending || service.ctx.Err() != nil {
		return
	}
	if share.nodes == nil {
		share.nodes = make(map[string]struct{})
	}
	if _, retained := share.nodes[address]; retained {
		return
	}
	share.nodes[address] = struct{}{}
	service.nodes.retain(address)
}

func (share *ShareAuthorization) releaseNodesLocked() {
	for address := range share.nodes {
		share.service.nodes.release(address)
	}
	clear(share.nodes)
}

func (share *ShareAuthorization) beginOfficialUse() {
	service := share.service
	service.mu.Lock()
	defer service.mu.Unlock()
	if share.attribution == attributionClosed || service.ctx.Err() != nil {
		return
	}
	if _, active := service.officialShares[share]; active {
		return
	}
	if service.officialShares == nil {
		service.officialShares = make(map[*ShareAuthorization]struct{})
	}
	service.officialShares[share] = struct{}{}
	// A new share may recheck the policy. Extra routes on an existing share
	// and periodic local reads must never restart a paused registration.
	state, _ := service.registrationStatusLocked(service.state, service.config.Now())
	if share.credential == nil && state == RegistrationPaused {
		service.workflow.mailPause = Failure{}
		service.state, service.issue = Pending, Failure{}
		service.emitStateChanged(service.ctx, RegistrationPaused, Pending, Failure{}, time.Time{}, nil)
	}
	service.refreshDemandChangedLocked()
}

func (source *Source) ReserveRegistrationAuthorization() serviceauthority.RegistrationAuthorization {
	return source.reserveRegistrationAuthorization(false)
}

// ReserveRecoveryAuthorization reserves authorization for a relay that already
// admitted this share (generation > 0). Live relays remain the source of truth
// for anonymous recovery so a cached negative descriptor cannot kill a live route.
func (source *Source) ReserveRecoveryAuthorization() serviceauthority.RegistrationAuthorization {
	return source.reserveRegistrationAuthorization(true)
}

// InvalidateAnonymous evicts a stale cached anonymous permission after a live
// relay rejects anonymous admission during startup and marks this relay
// ineligible for anonymous admission for the remainder of this share.
func (source *Source) InvalidateAnonymous() {
	share := source.share
	mu := share.mutex()
	mu.Lock()
	defer mu.Unlock()
	if share.attribution != attributionClosed {
		if share.anonymousRejected == nil {
			share.anonymousRejected = make(map[string]struct{})
		}
		share.anonymousRejected[source.address] = struct{}{}
	}
	if share.service != nil {
		share.service.nodes.invalidateAnonymous(source.address)
	}
}

func (share *ShareAuthorization) rejectedAnonymousLocked(address string) bool {
	_, rejected := share.anonymousRejected[address]
	return rejected
}

// A directory-only share has no account alternative even before its first
// registration. In-flight anonymous attempts with an account can still roll back.
func (share *ShareAuthorization) anonymousOnlyLocked() bool {
	return share.service == nil || share.attribution == attributionAnonymous
}

func (source *Source) resolveNode() (Node, bool) {
	if source.share.service == nil {
		// Directory-only routes have no ticket or cached node policy to verify.
		return Node{}, true
	}
	return source.share.service.resolveOfficialNode(source.address)
}

func (source *Source) reserveRegistrationAuthorization(recovering bool) serviceauthority.RegistrationAuthorization {
	node, official := source.resolveNode()
	if !official {
		return deniedAuthorization("relay is no longer a current official node")
	}
	share := source.share
	mu := share.mutex()
	mu.Lock()
	defer mu.Unlock()
	authorization := source.authorizationLocked(node, recovering)
	if authorization.State == serviceauthority.AdmissionReady && share.attribution == attributionPending {
		authorization.Reservation = share.reserveAttributionLocked(authorization.Anonymous)
	}
	return authorization
}

func (source *Source) authorizationLocked(node Node, recovering bool) serviceauthority.RegistrationAuthorization {
	share := source.share
	service := share.service
	if share.attribution == attributionClosed {
		return deniedAuthorization("share authorization is closed")
	}
	if share.anonymousOnlyLocked() {
		if !recovering && source.anonymousDisallowedLocked(node) {
			return serviceauthority.RegistrationAuthorization{
				State: serviceauthority.AdmissionAnonymousDisallowed,
				Cause: errors.New("relay does not allow anonymous shares"),
			}
		}
		// The relay enforces its current anonymous policy. Once a relay has already
		// admitted this share (recovering) or when policy is uncached, let the live
		// relay decide instead of blocking on local cache.
		return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionReady, Anonymous: true}
	}
	if share.loading != nil {
		return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionPendingSetup, Changed: share.loading}
	}
	if share.selectionErr != nil {
		// Unreadable state can conceal a different login or an explicit denial.
		// Surface persistent local file errors for user repair instead of looping
		// forever in temporary-failure wait.
		state := serviceauthority.AdmissionTemporaryFailure
		if isLocalStoreError(share.selectionErr) || service.state == StorageError {
			state = serviceauthority.AdmissionUserActionRequired
		}
		return serviceauthority.RegistrationAuthorization{
			State: state, Changed: service.changed, Cause: share.selectionErr,
		}
	}
	return source.selectAuthorizationLocked(node)
}

func (share *ShareAuthorization) reserveAttributionLocked(anonymous bool) serviceauthority.RegistrationReservation {
	service := share.service
	if share.reservation == nil {
		identity := attributionAccount
		retainedCredential := false
		if anonymous {
			identity = attributionAnonymous
		} else if share.credential == nil {
			share.credential = service.retainCredentialLocked(service.record)
			retainedCredential = share.credential != nil
		}
		share.reservation = &attributionReservation{
			identity:           identity,
			retainedCredential: retainedCredential,
		}
		if identity == attributionAnonymous && service != nil {
			service.notifyLocked()
		}
	}
	reservation := share.reservation
	reservation.inFlight++
	finished := false
	return func(delivery serviceauthority.RegistrationDelivery) serviceauthority.ShareAttribution {
		mu := share.mutex()
		mu.Lock()
		defer mu.Unlock()
		if finished || share.reservation != reservation {
			return share.attribution.public()
		}
		finished = true
		reservation.inFlight--
		if delivery == serviceauthority.RegistrationNotSent {
			if reservation.inFlight == 0 {
				share.reservation = nil
				if reservation.retainedCredential {
					share.releaseCredentialLocked()
					service.refreshDemandChangedLocked()
				} else if service != nil {
					service.notifyLocked()
				}
			}
			return share.attribution.public()
		}

		// An acknowledgement can be lost after admission. Keep later attempts
		// on the same attribution as any registration the relay could retain.
		share.settleAttributionLocked(reservation.identity)
		share.reservation = nil
		if service != nil {
			share.finishSelectionLocked()
		}
		return share.attribution.public()
	}
}

func (share *ShareAuthorization) finishSelectionLocked() {
	// Settled shares no longer need discovery or credentials for a fallback.
	share.releaseNodesLocked()
	if share.attribution == attributionAnonymous {
		fallback := share.fallbackCredentialLocked()
		share.releaseCredentialLocked()
		share.service.refreshDemandChangedLocked()
		share.service.emitAnonymousFallback(fallback, share.service.state)
	}
}

func (source *Source) selectAuthorizationLocked(node Node) serviceauthority.RegistrationAuthorization {
	share := source.share
	service := share.service
	record := service.record
	if share.credential != nil {
		record = share.credential.record
	}
	record = service.withDenialLocked(record)
	if record.Denial != "" {
		return serviceauthority.RegistrationAuthorization{
			State: serviceauthority.AdmissionDenied,
			Cause: &admissionFailure{Failure: denialFailure(record.Denial)},
		}
	}
	identity := share.attribution
	if share.reservation != nil {
		identity = share.reservation.identity
	}
	if identity == attributionAnonymous {
		if source.anonymousPolicyLocked(node) == nodeAnonymousPermitted {
			return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionReady, Anonymous: true}
		}
		// Only an anonymous-capable node can join this reservation. A ticket
		// becoming available cannot replace the identity of an in-flight dial.
		return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionPendingAttribution, Changed: service.changed}
	}
	if service.validTicket(record) && service.currentGenerationLocked(record) {
		return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionReady, Bearer: record.Ticket}
	}
	wait := share.accountWaitLocked(identity, record)
	if identity == attributionPending && share.allowsAnonymousFallbackLocked(record) {
		policy := source.anonymousPolicyLocked(node)
		blocked := proxyroute.OnlyFailure(wait.Cause).RequiresAction()
		// Before ending startup, allow the initial signed policy to authorize
		// an anonymous path independent of the blocked account service.
		if source.discover && policy == nodeAnonymousUnknown &&
			(wait.State == serviceauthority.AdmissionUserActionRequired || blocked) {
			policy = service.nodes.initialPolicy(source.address, node)
		}
		switch policy {
		case nodeAnonymousPermitted:
			return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionReady, Anonymous: true}
		case nodeAnonymousDiscovering:
			return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionPendingSetup, Changed: service.changed}
		}
		if _, retained := share.nodes[source.address]; retained && blocked {
			delete(share.nodes, source.address)
			service.nodes.release(source.address)
		}
	}
	if wait.State == serviceauthority.AdmissionExpired && !record.sameDevice(service.record) {
		service.refreshCredentialLocked(share.credential)
	}
	return wait
}

func (share *ShareAuthorization) accountWaitLocked(identity shareAttribution, record Record) serviceauthority.RegistrationAuthorization {
	service := share.service
	authorization := serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionPendingSetup, Changed: service.changed}
	now := service.config.Now()
	state, issue := service.registrationStatusLocked(service.state, now)
	proxy := issue.ConnectionIssue.proxyFailure()
	switch {
	case share.credential != nil && !record.sameDevice(service.record):
		authorization.State = serviceauthority.AdmissionExpired
	case state == Unavailable && proxy != nil:
		// Expired evidence can outlive the share that caused it. A fresh
		// attempt must recheck a rejection before retiring the route.
		// Transient outages already have a worker retry scheduled.
		if proxy.RequiresAction() && !service.retryAt.IsZero() && !now.Before(service.retryAt) {
			service.wakeRefreshLocked()
			return authorization
		}
		authorization.State = serviceauthority.AdmissionTemporaryFailure
		authorization.Cause = &admissionFailure{Failure: issue, cause: proxy}
	case identity == attributionAccount:
		authorization.State = serviceauthority.AdmissionExpired
	case state == StorageError || state == RegistrationPaused:
		authorization.State, authorization.Cause = serviceauthority.AdmissionUserActionRequired, &admissionFailure{Failure: issue}
	case state == Unavailable:
		authorization.State, authorization.Cause = serviceauthority.AdmissionTemporaryFailure, &admissionFailure{Failure: issue}
	case record.Credential != nil:
		authorization.State = serviceauthority.AdmissionExpired
	case state == RegistrationRequired || state == EmailRequired:
		authorization.State = serviceauthority.AdmissionUserActionRequired
	}
	return authorization
}

// A logged-in share waits for a pending ticket renewal so a faster anonymous
// node discovery cannot downgrade it and lock out account-only nodes. Once
// renewal enters failure backoff, permitted anonymous nodes remain usable.
func (share *ShareAuthorization) allowsAnonymousFallbackLocked(record Record) bool {
	if share.service.state == StorageError {
		return false
	}
	if record.Credential == nil {
		return true
	}
	if share.credential != nil && !record.sameDevice(share.service.record) {
		return share.credential.retry > 0
	}
	return share.service.state == Unavailable && share.service.config.Now().Before(share.service.retryAt)
}

// EligibleForShare reports whether this relay remains compatible with the
// share's committed attribution when freezing published link candidates.
func (source *Source) EligibleForShare() bool {
	node, official := source.resolveNode()
	if !official {
		return false
	}
	share := source.share
	mu := share.mutex()
	mu.Lock()
	defer mu.Unlock()
	if share.attribution == attributionClosed {
		return false
	}
	return !share.anonymousOnlyLocked() || !source.anonymousDisallowedLocked(node)
}

func (source *Source) anonymousDisallowedLocked(node Node) bool {
	share := source.share
	return share.rejectedAnonymousLocked(source.address) ||
		(share.service != nil && share.service.nodes.policy(source.address, node) == nodeAnonymousDisallowed)
}

func (source *Source) anonymousPolicyLocked(node Node) nodeAnonymousPolicy {
	// Never re-issue an anonymous attempt on a relay that already refused
	// anonymous admission during this share; this prevents tight retry loops if
	// a proxy serves a stale descriptor and ensures account fallback proceeds.
	if source.share.rejectedAnonymousLocked(source.address) {
		return nodeAnonymousDisallowed
	}
	service := source.share.service
	policy := service.nodes.policy(source.address, node)
	if source.discover && policy != nodeAnonymousPermitted {
		source.share.retainNodeLocked(source.address)
	}
	return policy
}

func deniedAuthorization(reason string) serviceauthority.RegistrationAuthorization {
	return serviceauthority.RegistrationAuthorization{State: serviceauthority.AdmissionDenied, Cause: errors.New(reason)}
}

func (share *ShareAuthorization) fallbackCredentialLocked() *Credential {
	if share.credential == nil || share.credential.record.Credential == nil {
		return nil
	}
	credential := *share.credential.record.Credential
	return &credential
}

func (service *Service) emitAnonymousFallback(credential *Credential, state State) {
	if credential == nil || !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"state": diagnostics.Text(string(state))}
	credentialFields(fields, credential)
	service.emitDiagnostic("account_share_anonymous_fallback", fields)
}
