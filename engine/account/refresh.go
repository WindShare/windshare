package account

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

const ticketPath = "/v1/accounts/ticket"

type refreshDemand struct {
	setup   bool
	monitor bool
}

func (demand refreshDemand) active() bool {
	return demand.setup || demand.monitor
}

func (service *Service) refreshDemandLocked() refreshDemand {
	if service.ctx.Err() != nil {
		return refreshDemand{}
	}
	demand := refreshDemand{monitor: service.accountViews != 0}
	for share := range service.officialShares {
		// A share retaining a previous login refreshes that credential on demand.
		if share.credential == nil || share.credential.record.sameDevice(service.record) {
			demand.setup = true
			break
		}
	}
	return demand
}

func (service *Service) refreshDemand() refreshDemand {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.refreshDemandLocked()
}

// A configured or anonymous relay can keep the share open long after its
// blocked account routes retired. Only a live account session still needs
// automatic recovery. New shares and interactive requests wake the worker.
func (service *Service) shouldPoll() bool {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.state == Unavailable {
		switch service.issue.ConnectionIssue {
		case ConnectionProxyConfig:
			return false
		case ConnectionProxyAuth, ConnectionProxyCertificate:
			for share := range service.officialShares {
				if share.attribution == attributionAccount && (share.credential == nil || share.credential.record.sameDevice(service.record)) {
					return true
				}
			}
			return service.accountViews != 0
		}
	}
	return service.refreshDemandLocked().active()
}

func (service *Service) refreshDemandChangedLocked() {
	demand := service.refreshDemandLocked()
	if service.config.Diagnostics.Enabled() {
		service.emitDiagnostic("account_refresh_demand_changed", diagnostics.Fields{
			"official_shares": diagnostics.Int(int64(len(service.officialShares))),
			"account_views":   diagnostics.Int(int64(service.accountViews)),
			"active":          diagnostics.Bool(demand.active()),
			"automatic_setup": diagnostics.Bool(demand.setup),
			"monitor":         diagnostics.Bool(demand.monitor),
		})
	}
	service.notifyLocked()
	service.wakeRefreshLocked()
}

func (service *Service) wakeRefreshLocked() {
	select {
	case service.wake <- struct{}{}:
	default:
	}
}

const persistentStoreFailureThreshold = 2

type refreshSchedule struct {
	observed      Record
	monitor       bool
	next          time.Time
	backoffUntil  time.Time
	retry         time.Duration
	storeFailures int
}

func (service *Service) run() {
	schedule := refreshSchedule{retry: MinimumRetry}
	timer := time.NewTimer(PollInterval)
	timer.Stop()
	defer timer.Stop()
	var due <-chan time.Time
	for {
		select {
		case <-service.ctx.Done():
			return
		case <-service.wake:
		case <-due:
		}
		timer.Stop()
		due = nil

		// Even an idle wake must release a pending lookup if the last share
		// closed while the command was handing it off.
		renewal, err := service.beginOperation(service.ctx)
		if err != nil {
			return
		}
		service.pollLocked(service.ctx, &schedule, renewal)
		<-service.operation
		// Keep deadlines across idle periods so reopening respects backoff.
		if service.shouldPoll() {
			delay := PollInterval
			if !schedule.next.IsZero() {
				delay = min(PollInterval, max(MinimumRetry, schedule.next.Sub(service.config.Now())))
			}
			timer.Reset(delay)
			due = timer.C
		}
	}
}

// The command lock spans the failure transition so a late poll cannot
// replace a newer interactive registration state.
func (service *Service) pollLocked(ctx context.Context, schedule *refreshSchedule, renewal *ticketLookup) {
	if renewal != nil {
		defer renewal.cancel()
	}
	service.mu.Lock()
	demand, beforeRead := service.refreshDemandLocked(), service.record
	service.mu.Unlock()
	if !demand.active() {
		return
	}
	read := service.load
	if demand.setup {
		read = service.loadOrInitialize
	}
	record, err := service.syncSelection(ctx, read, nil)
	if err != nil {
		service.handleLocalPollFailure(schedule, beforeRead, err)
		return
	}
	schedule.storeFailures = 0
	// A different process can still install a new credential. Restricted
	// setups require an explicit check, never another automatic registration.
	if !record.allowsBackgroundRefresh() || service.registrationPaused() {
		*schedule = refreshSchedule{retry: MinimumRetry}
		return
	}
	if !demand.setup && record.Credential == nil {
		if !schedule.next.IsZero() {
			state, issue := service.cachedState(record)
			service.transition(ctx, record, state, issue, time.Time{})
		}
		*schedule = refreshSchedule{retry: MinimumRetry}
		return
	}
	now := service.config.Now()
	service.observeRefresh(schedule, record, demand.monitor, now)
	if now.Before(schedule.next) {
		return
	}
	// Recheck after the store read. A view can disappear or a share can finish
	// while the worker waits for local state.
	demand = service.refreshDemand()
	if !demand.active() || !demand.setup && record.Credential == nil {
		return
	}
	needsTicket := service.needsTicket(record)
	if needsTicket {
		service.transition(ctx, record, Refreshing, Failure{}, time.Time{})
	}
	if needsTicket && renewal.appliesTo(record) {
		err = service.renewFromLookup(ctx, record, renewal)
	} else {
		_, err = service.refreshRecord(ctx, record, record.liveStep(now))
	}
	service.scheduleNextRefresh(schedule, record, err)
}

// Keep polling the local store so a login or a new proof from another process
// can unblock the share without submitting the same registration again.
func (service *Service) registrationPaused() bool {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.workflow.mailPause.Code != ""
}

func (service *Service) handleLocalPollFailure(schedule *refreshSchedule, record Record, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		schedule.storeFailures = 0
		service.scheduleNextRefresh(schedule, record, err)
		return
	}
	schedule.storeFailures++
	if isLocalStoreError(err) || schedule.storeFailures >= persistentStoreFailureThreshold {
		service.mu.Lock()
		service.recordStorageErrorLocked(err)
		service.mu.Unlock()
		schedule.retry = MinimumRetry
		schedule.backoffUntil = time.Time{}
		schedule.next = service.config.Now().Add(PollInterval)
		return
	}
	service.scheduleNextRefresh(schedule, record, err)
}

func (service *Service) scheduleNextRefresh(schedule *refreshSchedule, record Record, err error) {
	now := service.config.Now()
	// A renewal already visible to readers should keep its normal refresh
	// schedule. A rejected request can also have written a denial.
	if err != nil && (remoteOutcome(err) != Confirmed || !writeApplied(err)) {
		issue := DescribeFailure(err)
		if record.Credential == nil && issue.Code == FailureRegistrationUnavailable {
			// Submission already published the pause, possibly after retiring a proof.
			*schedule = refreshSchedule{retry: MinimumRetry}
			return
		}
		refusal := authorityDenial(err)
		if issue.Code == FailureCredentialRevoked || record.Credential == nil && refusal != nil {
			*schedule = refreshSchedule{retry: MinimumRetry}
			service.transition(service.ctx, record, Denied, issue, time.Time{})
			return
		}
		state, delay := Unavailable, rateLimitDelay(schedule.retry, err)
		if refusal != nil {
			state, delay = Denied, MaximumRetry
		}
		schedule.retry = min(schedule.retry*2, MaximumRetry)
		schedule.backoffUntil = now.Add(delay)
		schedule.next = schedule.backoffUntil
		service.transition(service.ctx, record, state, issue, schedule.next)
		return
	}
	schedule.retry = MinimumRetry
	schedule.backoffUntil = time.Time{}
	service.mu.Lock()
	current := cloneRecord(service.record)
	monitor := service.accountViews != 0
	service.mu.Unlock()
	schedule.observed = current
	schedule.monitor = monitor
	next := now.Add(RefreshInterval)
	if !monitor {
		if renewal := service.ticketRefreshAt(current, now, false); renewal.After(next) {
			next = renewal
		}
	}
	schedule.next = next
}

func (service *Service) observeRefresh(schedule *refreshSchedule, record Record, monitor bool, now time.Time) {
	previous := schedule.observed
	previousMonitor := schedule.monitor
	schedule.observed = record
	schedule.monitor = monitor
	sourceChanged := !previous.sameSessionSource(record)
	newGeneration := previous.Certificate != record.Certificate
	if sourceChanged || newGeneration {
		schedule.next, schedule.backoffUntil, schedule.retry = time.Time{}, time.Time{}, MinimumRetry
	}
	if record.Credential == nil {
		if !reflect.DeepEqual(previous.Registration, record.Registration) {
			schedule.next, schedule.backoffUntil = time.Time{}, time.Time{}
		}
		return
	}
	// A command can resolve a refusal while this worker waits for the
	// operation lock. Reuse its deadline even if the old ticket was long-lived.
	if record.Denial != "" {
		service.mu.Lock()
		if record.sameDevice(service.record) {
			schedule.next, schedule.backoffUntil = service.retryAt, service.retryAt
		}
		service.mu.Unlock()
		return
	}
	recordChanged := sourceChanged || newGeneration || previous.Ticket != record.Ticket || previous.Denial != record.Denial
	monitorChanged := previousMonitor != monitor
	// Profile edits are independent of ticket freshness and retry backoff.
	if !recordChanged && !monitorChanged {
		return
	}
	next := service.ticketRefreshAt(record, now, monitor)
	if recordChanged {
		if next.After(now) {
			schedule.next, schedule.backoffUntil, schedule.retry = next, time.Time{}, MinimumRetry
			service.transition(service.ctx, record, Ready, Failure{}, next)
			if service.config.Diagnostics.Enabled() {
				fields := diagnostics.Fields{}
				credentialFields(fields, record.Credential)
				timestampField(fields, "refresh_at", next)
				service.emitDiagnostic("account_refresh_satisfied_by_ticket", fields)
			}
		}
		return
	}
	// Switching between background share renewal and an open account view
	// adjusts cadence immediately without bypassing active retry backoff.
	if schedule.backoffUntil.After(next) {
		next = schedule.backoffUntil
	}
	schedule.next = next
}

func (service *Service) ticketRefreshAt(record Record, now time.Time, monitor bool) time.Time {
	ticket, valid := service.usableTicket(record, now)
	if !valid {
		return time.Time{}
	}
	// A signer ahead of the local clock must not lengthen the refresh cadence.
	issuedAt := time.Unix(int64(ticket.IssuedAt), 0)
	if issuedAt.After(now) {
		issuedAt = now
	}
	expiresAt := time.Unix(int64(ticket.ExpiresAt), 0)
	usableUntil := expiresAt.Add(-TicketMargin)
	if !monitor {
		// Relay nodes maintain per-minute entitlements for resident shares; clients
		// only renew long-lived identity tickets ahead of expiry unless a view is open.
		lead := expiresAt.Add(-TicketRenewalLead)
		if lead.After(issuedAt) && lead.Before(usableUntil) {
			return lead
		}
		return usableUntil
	}
	next := issuedAt.Add(RefreshInterval)
	for _, cutoff := range []time.Time{
		usableUntil,
		time.Unix(int64(ticket.Entitlement.ValidUntil), 0),
	} {
		if cutoff.Before(next) {
			next = cutoff
		}
	}
	return next
}

// RefreshOnce runs one explicit attempt without activating background maintenance.
// A usable cached ticket can coexist with an unfinished or failed attempt.
func (service *Service) RefreshOnce(ctx context.Context) (outcome RefreshOutcome, err error) {
	if service == nil {
		return "", ErrNotConfigured
	}
	// Bound the wait for the operation and the store as well as the request.
	ctx = service.commandContext(ctx, CommandRefresh)
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	var record Record
	op := CommandRefresh
	defer func() {
		if op == CommandRegister && remoteOutcome(err) == NotSubmitted {
			op = CommandRefresh
		}
		err = op.bindFailure(record, err)
		if service.config.Diagnostics.Enabled() {
			fields := diagnostics.Fields{"outcome": diagnostics.Text(string(outcome))}
			credentialFields(fields, record.Credential)
			if outcome == RefreshSucceeded {
				fields["remote_outcome"] = diagnostics.Text(string(Confirmed))
			}
			service.emitCommandResult(ctx, "account_refresh_attempt_completed", op, err, fields)
		}
	}()
	if err := service.lockOperation(ctx); err != nil {
		return "", err
	}
	defer func() { <-service.operation }()
	record, err = service.syncRecord(ctx)
	if err != nil {
		return "", err
	}
	if record.Credential == nil && record.Denial != "" {
		op = CommandResume
		ctx = service.withRegistrationOrigin(ctx, record)
		if err := service.checkRegistration(ctx, record); err != nil {
			return "", err
		}
		return RefreshSucceeded, nil
	}
	var cached *RegistrationStep
	if record.Credential == nil {
		op = CommandRegister
		cached = record.stepForRetry(service.config.Now())
		// Only a new admission request can resolve an earlier submission.
		if cached == nil {
			ctx = service.withRegistrationOrigin(ctx, record)
		}
	}
	return service.refreshRecord(ctx, record, cached)
}

func (service *Service) syncRecord(ctx context.Context) (Record, error) {
	return service.syncSelection(ctx, service.loadOrInitialize, nil)
}

func (service *Service) loadOrInitialize(ctx context.Context) (Record, error) {
	record, err := service.load(ctx)
	// The CLI and desktop must agree on the setup secret before either contacts the authority.
	if err == nil && record.Credential == nil && record.SetupSecret == "" {
		return service.initialize(ctx)
	}
	return record, err
}

func (service *Service) refreshRecord(ctx context.Context, record Record, cached *RegistrationStep) (RefreshOutcome, error) {
	if record.Credential != nil {
		if err := service.requestTicket(ctx, record); err != nil {
			return "", err
		}
		return RefreshSucceeded, nil
	}
	step, err := service.pendingRegistration(ctx, record, record.Registration.refreshIntent(), cached)
	if err != nil {
		return "", err
	}
	if step == nil {
		return RefreshSucceeded, nil
	}
	service.transitionRegistration(ctx, record, step)
	if step.Challenge.Mode == emailChallenge {
		if step.Challenge.HasEmailCode(service.config.Now()) {
			return RefreshNeedsEmailCode, nil
		}
		return RefreshNeedsEmail, nil
	}
	return RefreshNeedsRegistration, nil
}

// A profile check has a short wait budget. When the current credential needs
// renewal, the same authority read can outlive that wait for a concurrent share.
type ticketLookup struct {
	origin commandTrace
	record Record
	cancel context.CancelFunc
	done   chan struct{}
	reply  session
	err    error
}

func (lookup *ticketLookup) appliesTo(record Record) bool {
	return lookup != nil && lookup.record.sameDevice(record) && lookup.record.Certificate == record.Certificate
}

func (lookup *ticketLookup) wait(ctx context.Context) (session, error) {
	select {
	case <-lookup.done:
		return lookup.reply, lookup.err
	case <-ctx.Done():
		return session{}, ctx.Err()
	}
}

func (service *Service) needsTicket(record Record) bool {
	return record.Credential != nil && record.Denial == "" && !service.validTicket(record)
}

func (service *Service) lookupForRenewal(ctx context.Context, record Record) (session, error) {
	// Demand can arrive while the check is in flight. Give the request the
	// ordinary renewal deadline, but bound the command's own wait separately.
	check, stop := context.WithTimeout(ctx, outcomeCheckTimeout)
	defer stop()
	service.mu.Lock()
	if service.ctx.Err() != nil {
		service.mu.Unlock()
		return session{}, service.ctx.Err()
	}
	request, cancel := context.WithCancel(service.ctx)
	lookup := &ticketLookup{origin: traceOf(ctx), record: record, cancel: cancel, done: make(chan struct{})}
	service.workers.Go(func() {
		defer cancel()
		defer close(lookup.done)
		lookup.reply, lookup.err = service.lookupTicket(request, record, RequestTimeout)
	})
	service.mu.Unlock()

	reply, err := lookup.wait(check)
	if err != nil {
		// Explicit denials are applied immediately by checkProfile. Only
		// outstanding reads and transient failures need a scheduler handoff.
		service.mu.Lock()
		if authorityDenial(err) == nil && ctx.Err() == nil && lookup.appliesTo(service.record) && service.refreshDemandLocked().active() {
			service.renewal = lookup
			service.wakeRefreshLocked()
		} else {
			cancel()
		}
		service.mu.Unlock()
	}
	return reply, err
}

func (service *Service) renewFromLookup(ctx context.Context, record Record, lookup *ticketLookup) error {
	reply, err := lookup.wait(ctx)
	// Reuse only the network round trip. The scheduler still owns
	// verification, persistence, denials and backoff.
	err = service.finishIssuance(ctx, record, reply, err)
	if service.config.Diagnostics.Enabled() {
		fields := diagnostics.Fields{}
		credentialFields(fields, record.Credential)
		DescribeFailure(err).AddDiagnosticFields(fields)
		lookup.origin.addTo(fields)
		fields["reused"] = diagnostics.Bool(true)
		service.emitDiagnostic("account_refresh_reused_profile_lookup", fields)
	}
	return err
}

// A read after an uncertain change must use the original identity. Callers
// decide which replies are evidence before publishing a new session or denial.
func (service *Service) lookupTicket(ctx context.Context, record Record, timeout time.Duration) (session, error) {
	secret := record.SetupSecret
	if record.Credential != nil {
		secret = record.Credential.Secret
	}
	var result session
	err := service.callWithTimeout(ctx, ticketPath, secret, struct{}{}, &result, timeout)
	return result, err
}

func (service *Service) requestTicket(ctx context.Context, record Record) error {
	result, err := service.lookupTicket(ctx, record, RequestTimeout)
	return service.finishIssuance(ctx, record, result, err)
}

func (service *Service) finishIssuance(ctx context.Context, record Record, result session, err error) error {
	if err == nil {
		if record.Credential != nil {
			return service.install(ctx, record, result, sessionRefresh)
		}
		return service.installRegistration(ctx, record, result)
	}
	if refusal := authorityDenial(err); refusal != nil {
		return service.applyDenial(ctx, record, refusal)
	}
	return err
}

func rateLimitDelay(delay time.Duration, err error) time.Duration {
	if remote, ok := errors.AsType[*fault](err); ok && remote.Kind == "rate_limited" {
		return max(delay, time.Duration(min(remote.RetryAfter, maxRateLimitSeconds))*time.Second)
	}
	return delay
}
