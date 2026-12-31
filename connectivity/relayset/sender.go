// Package relayset coordinates independent relay endpoint lifecycles. Each
// endpoint retains registration/resume authority; the set only merges ingress.
package relayset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/windshare/windshare/connectivity/relayretry"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/transport/relayv2"
)

const MaximumEndpoints = 8

var ErrConfig = errors.New("invalid sender relay set configuration")

var errSourceCapacity = errors.New("community relay source capacity unavailable")

// RegistrationFailure retains endpoint identity across the aggregate readiness
// result, so applications can recover the rejected authority without parsing text.
type RegistrationFailure struct {
	URL   string
	Cause error
}

func (failure *RegistrationFailure) Error() string {
	return fmt.Sprintf("register %s: %v", networkendpoint.DisplayRelayAddress(failure.URL), failure.Cause)
}

func (failure *RegistrationFailure) Unwrap() error { return failure.Cause }

type SenderEndpoint interface {
	WaitReady(context.Context) error
	ObserveRegistration(func(RegistrationUpdate))
	Wake()
	Accept(context.Context) (*relayv2.Channel, error)
	StopRecovery()
	Cleanup(context.Context) error
}
type SenderFactory func(context.Context, string) (SenderEndpoint, error)

type Sender struct {
	ctx                   context.Context
	cancel                context.CancelFunc
	mu                    sync.Mutex
	endpoints             []SenderEndpoint
	pendingRegistrations  int
	registrationErrors    []*RegistrationFailure
	routes                map[string]routeRegistration
	admissions            *NetworkAdmissions
	startup               *startupFallback
	cancelDiscovery       context.CancelFunc
	cancelRoute           map[string]context.CancelFunc
	stopping              bool
	frozen                bool
	observer              func(SenderStatus)
	lastAuthorization     AuthorizationAction
	everReady             bool
	firstReady            string
	ready                 chan struct{}
	readyOnce             sync.Once
	incoming              chan *relayv2.Channel
	workers               sync.WaitGroup
	stopOnce, cleanupOnce sync.Once
	cleanupDone           chan struct{}
	cleanupError          error
}

func NewSender(parent context.Context, urls []string, dial SenderFactory) (*Sender, error) {
	return newSender(parent, urls, nil, dial, nil)
}

func newSender(parent context.Context, urls []string, fallback *startupFallback, dial SenderFactory, admissions *NetworkAdmissions) (*Sender, error) {
	if parent == nil || dial == nil || len(urls) == 0 || len(urls) > MaximumEndpoints {
		return nil, ErrConfig
	}
	all := slices.Clone(urls)
	if fallback != nil {
		for _, wave := range fallback.standbyWaves {
			all = append(all, wave...)
		}
	}
	seen := make(map[string]bool, len(all))
	for _, url := range all {
		if url == "" || seen[url] {
			return nil, ErrConfig
		}
		seen[url] = true
	}
	ctx, cancel := context.WithCancel(parent)
	set := &Sender{ctx: ctx, cancel: cancel, ready: make(chan struct{}), startup: fallback, admissions: admissions,
		incoming: make(chan *relayv2.Channel, MaximumEndpoints), cleanupDone: make(chan struct{}),
		routes: make(map[string]routeRegistration), cancelRoute: make(map[string]context.CancelFunc)}
	set.mu.Lock()
	// Discovery owns no registration slot. A known deadline can expire
	// before the first referral arrives, even when the link is full.
	for _, url := range urls {
		set.startLocked(url, dial)
	}
	if fallback != nil && fallback.discover != nil {
		set.startDiscoveryLocked(fallback)
	}
	set.mu.Unlock()
	return set, nil
}

func (s *Sender) startLocked(url string, dial SenderFactory) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelRoute[url] = cancel
	s.routes[url] = routeRegistration{}
	s.pendingRegistrations++
	s.workers.Add(1)
	go s.run(ctx, url, dial)
}

func (s *Sender) run(ctx context.Context, url string, dial SenderFactory) {
	defer s.workers.Done()
	endpoint, err := s.prepareEndpoint(ctx, url, dial)
	if !s.registerDialed(url, endpoint) {
		if endpoint != nil {
			endpoint.StopRecovery()
		}
		return
	}
	if err == nil && endpoint == nil {
		err = ErrConfig
	}
	if err == nil {
		endpoint.ObserveRegistration(func(update RegistrationUpdate) {
			s.setRegistration(url, routeRegistration{state: update.State, retryAt: update.RetryAt})
		})
		err = endpoint.WaitReady(ctx)
	}
	selected, notifyFallback := s.finishRegistration(url, err)
	if notifyFallback != nil {
		notifyFallback()
	}
	if !selected || endpoint == nil || err != nil {
		if !selected && endpoint != nil {
			endpoint.StopRecovery()
		}
		return
	}
	s.acceptEndpoint(ctx, url, endpoint)
}

// A cold Origin check precedes the registration lifecycle. Yield its slot
// to startup alternatives without making the only remaining route terminal.
func (s *Sender) prepareEndpoint(ctx context.Context, url string, dial SenderFactory) (SenderEndpoint, error) {
	for {
		endpoint, err := dial(ctx, url)
		wait, deferred := errors.AsType[*relayretry.Deferred](err)
		if !deferred || endpoint != nil || s.admissions == nil {
			return endpoint, err
		}
		s.setRegistration(url, routeRegistration{state: registrationProbeDeferred, retryAt: wait.Until})
		clock := s.admissions.clock
		if err := clock.Wait(ctx, max(0, wait.Until.Sub(clock.Now())), nil); err != nil {
			return nil, err
		}
		s.setRegistration(url, routeRegistration{state: RegistrationPending})
	}
}

func (s *Sender) registerDialed(url string, endpoint SenderEndpoint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if endpoint != nil {
		s.endpoints = append(s.endpoints, endpoint)
	}
	_, selected := s.routes[url]
	if !selected {
		s.finishPendingLocked()
	}
	return selected
}

func (s *Sender) finishRegistration(url string, err error) (bool, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, selected := s.routes[url]
	var notifyFallback func()
	if selected && err != nil {
		notifyFallback = s.recordRegistrationFailureLocked(url, err)
	} else if selected && s.firstReady == "" {
		s.firstReady = url
		s.endStartupLocked()
	}
	s.finishPendingLocked()
	return selected, notifyFallback
}

// An admission can arrive before WaitReady returns. Neither recovery nor
// shutdown should reopen candidate selection or ask for account setup.
func (s *Sender) startupOpenLocked() bool {
	return !s.everReady && s.firstReady == "" && !s.frozen && !s.stopping && s.ctx.Err() == nil
}

// A quota notification may depend on an unrelated share ending. Keep
// listening while another route or this round's discovery can make progress,
// but never strand the caller waiting for that unrelated share to close.
func (s *Sender) settleStartupLocked() {
	defer s.publishStatusLocked()
	if !s.startupOpenLocked() || s.cancelDiscovery != nil {
		return
	}
	for _, reg := range s.routes {
		if !reg.terminal && reg.state != RegistrationWaitingSource {
			return
		}
	}
	for url, reg := range s.routes {
		if !reg.terminal {
			s.registrationErrors = append(s.registrationErrors, &RegistrationFailure{URL: url, Cause: errSourceCapacity})
			s.retireRouteLocked(url)
		}
	}
	s.endStartupLocked()
}

func (s *Sender) endStartupLocked() {
	if s.cancelDiscovery != nil {
		s.cancelDiscovery()
	}
	if s.startup != nil {
		for standby := range s.startup.suspended {
			s.retireRouteLocked(standby)
		}
		s.startup = nil
	}
}

func (s *Sender) recordRegistrationFailureLocked(url string, err error) func() {
	shareIncompatible := isShareIncompatibleRouteError(err)
	notifyFallback, retired := s.transitionRegistrationLocked(url, routeRegistration{terminal: true}, shareIncompatible)
	if !retired {
		s.registrationErrors = append(s.registrationErrors, &RegistrationFailure{URL: url, Cause: err})
	}
	return notifyFallback
}

func (s *Sender) finishPendingLocked() {
	s.pendingRegistrations--
	if s.firstReady != "" || s.pendingRegistrations == 0 {
		s.readyOnce.Do(func() { close(s.ready) })
	}
}

func (s *Sender) acceptEndpoint(ctx context.Context, url string, endpoint SenderEndpoint) {
	for {
		channel, err := endpoint.Accept(ctx)
		if err != nil || channel == nil {
			s.setRegistration(url, routeRegistration{terminal: true})
			return
		}
		select {
		case s.incoming <- channel:
		case <-ctx.Done():
			_ = channel.Close()
			return
		}
	}
}

func (s *Sender) Wake() {
	s.mu.Lock()
	endpoints := append([]SenderEndpoint(nil), s.endpoints...)
	s.mu.Unlock()
	for _, endpoint := range endpoints {
		endpoint.Wake()
	}
}

func (s *Sender) ReadyRelayURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstReady
}

type SenderRegistrations struct {
	// Candidates includes pending and previously admitted routes selected for this share.
	Candidates []string
	Admitted   []string
	Rejected   []string
}

// Registrations freezes what is known at publication. Pending candidates can
// still become useful after the first relay releases the share link.
func (s *Sender) Registrations() SenderRegistrations {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.registrationsLocked()
}

// FreezeRegistrations atomically retires active routes excluded from publication
// and returns the frozen registration snapshot. The keep predicate runs under
// s.mu and must be non-blocking and non-reentrant.
func (s *Sender) FreezeRegistrations(keep func(string) bool) SenderRegistrations {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frozen = true
	s.endStartupLocked()
	var retired bool
	if keep != nil {
		for url, registration := range s.routes {
			if registration.terminal || url == s.firstReady || keep(url) {
				continue
			}
			s.retireRouteLocked(url)
			retired = true
		}
	}
	if retired {
		s.publishStatusLocked()
	}
	return s.registrationsLocked()
}

func (s *Sender) registrationsLocked() SenderRegistrations {
	var snapshot SenderRegistrations
	for _, failure := range s.registrationErrors {
		snapshot.Rejected = append(snapshot.Rejected, failure.URL)
	}
	for url, registration := range s.routes {
		// An outage after a successful registration does not revoke its link hint.
		if !slices.Contains(snapshot.Rejected, url) {
			snapshot.Candidates = append(snapshot.Candidates, url)
		}
		if registration.state == RegistrationAvailable {
			snapshot.Admitted = append(snapshot.Admitted, url)
		}
	}
	slices.Sort(snapshot.Candidates)
	slices.Sort(snapshot.Admitted)
	slices.Sort(snapshot.Rejected)
	return snapshot
}

func (s *Sender) WaitReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-s.ready:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.firstReady != "" {
			return nil
		}
		return s.waitReadyErrorLocked()
	}
}

// waitReadyErrorLocked excludes share-incompatible route dispositions whenever
// any viable route failed with a non-incompatible error, keeping aggregate
// classification deterministic regardless of goroutine completion order.
func (s *Sender) waitReadyErrorLocked() error {
	var primary, incompatible []error
	for _, failure := range s.registrationErrors {
		if isShareIncompatibleRouteError(failure.Cause) {
			incompatible = append(incompatible, failure)
		} else {
			primary = append(primary, failure)
		}
	}
	if len(primary) > 0 {
		return errors.Join(primary...)
	}
	return errors.Join(incompatible...)
}

func (s *Sender) Accept(ctx context.Context) (*relayv2.Channel, error) {
	// Exhausting one relay's recovery window does not revoke sessions or direct
	// lanes admitted through it. Only the share owner ends aggregate ingress.
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	case channel := <-s.incoming:
		return channel, nil
	}
}

func (s *Sender) StopRecovery() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopping = true
		endpoints := append([]SenderEndpoint(nil), s.endpoints...)
		s.mu.Unlock()
		s.cancel()
		for _, endpoint := range endpoints {
			endpoint.StopRecovery()
		}
	})
}

func (s *Sender) Cleanup(ctx context.Context) error {
	s.StopRecovery()
	s.cleanupOnce.Do(func() {
		go func() {
			// A late successful dial is joined before taking the final ownership snapshot.
			s.workers.Wait()
			s.mu.Lock()
			endpoints := append([]SenderEndpoint(nil), s.endpoints...)
			s.mu.Unlock()
			failures := make(chan error, len(endpoints))
			var cleanup sync.WaitGroup
			for _, endpoint := range endpoints {
				cleanup.Go(func() { endpoint.StopRecovery(); failures <- endpoint.Cleanup(ctx) })
			}
			cleanup.Wait()
			close(failures)
			var causes []error
			for err := range failures {
				causes = append(causes, err)
			}
			for {
				select {
				case channel := <-s.incoming:
					_ = channel.Close()
				default:
					s.cleanupError = errors.Join(causes...)
					close(s.cleanupDone)
					return
				}
			}
		}()
	})
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-s.cleanupDone:
		return s.cleanupError
	}
}
