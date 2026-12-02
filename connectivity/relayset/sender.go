// Package relayset coordinates independent relay endpoint lifecycles. Each
// endpoint retains registration/resume authority; the set only merges ingress.
package relayset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/windshare/windshare/transport/relayv2"
)

const MaximumEndpoints = 8

var ErrConfig = errors.New("invalid sender relay set configuration")

// RegistrationFailure retains endpoint identity across the aggregate readiness
// result, so applications can recover the rejected authority without parsing text.
type RegistrationFailure struct {
	URL   string
	Cause error
}

func (failure *RegistrationFailure) Error() string {
	address, _, _ := strings.Cut(failure.URL, "?")
	return fmt.Sprintf("register %s: %v", address, failure.Cause)
}

func (failure *RegistrationFailure) Unwrap() error { return failure.Cause }

type SenderEndpoint interface {
	WaitReady(context.Context) error
	ObserveRegistration(func(RegistrationState))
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
	startup               *startupFallback
	cancelRoute           map[string]context.CancelFunc
	stopping              bool
	observer              func(SenderStatus)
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
	return newSender(parent, urls, nil, dial)
}

func newSender(parent context.Context, urls []string, fallback *startupFallback, dial SenderFactory) (*Sender, error) {
	if parent == nil || dial == nil || len(urls) == 0 || len(urls) > MaximumEndpoints {
		return nil, ErrConfig
	}
	all := slices.Clone(urls)
	if fallback != nil {
		all = append(all, fallback.canaries...)
		for _, wave := range fallback.later {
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
	set := &Sender{ctx: ctx, cancel: cancel, ready: make(chan struct{}), startup: fallback,
		incoming: make(chan *relayv2.Channel, MaximumEndpoints), cleanupDone: make(chan struct{}),
		routes: make(map[string]routeRegistration), cancelRoute: make(map[string]context.CancelFunc)}
	set.mu.Lock()
	for _, url := range urls {
		set.startLocked(url, dial)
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
	endpoint, err := dial(ctx, url)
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
		endpoint.ObserveRegistration(func(state RegistrationState) {
			s.setRegistration(url, routeRegistration{state: state})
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

func isAnonymousDisallowed(err error) bool {
	authErr, ok := errors.AsType[*AuthorizationError](err)
	return ok && authErr.State == AuthorizationAnonymousDisallowed
}

func (s *Sender) finishRegistration(url string, err error) (bool, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, selected := s.routes[url]
	var notifyFallback func()
	if selected && err == nil {
		if s.firstReady == "" {
			s.firstReady = url
		}
	} else if selected {
		notifyFallback = s.recordRegistrationFailureLocked(url, err)
	}
	s.finishPendingLocked()
	return selected, notifyFallback
}

func (s *Sender) recordRegistrationFailureLocked(url string, err error) func() {
	s.registrationErrors = append(s.registrationErrors, &RegistrationFailure{URL: url, Cause: err})
	if !isAnonymousDisallowed(err) {
		return s.setRegistrationLocked(url, routeRegistration{terminal: true})
	}
	current, exists := s.routes[url]
	if !exists || current.terminal {
		return nil
	}
	terminal := routeRegistration{terminal: true}
	// Mark the route terminal before advancing startup fallback so wave drops
	// prefer retiring this route and community standbys observe it as failed.
	s.routes[url] = terminal
	notifyFallback := s.advanceStartupLocked(url, terminal)
	// Exclude an account-only route from an already-anonymous share only while
	// another non-terminal route remains active (or was just promoted); keep it
	// terminal when no viable route remains so startup fails closed accurately.
	if _, stillSelected := s.routes[url]; stillSelected && s.hasOtherNonTerminalRouteLocked(url) {
		s.retireRouteLocked(url)
		if s.startup != nil {
			s.startup.dropActive(url)
		}
	}
	if !s.stopping && s.ctx.Err() == nil && s.observer != nil {
		s.observer(s.statusLocked())
	}
	return notifyFallback
}

func (s *Sender) hasOtherNonTerminalRouteLocked(excluded string) bool {
	for url, registration := range s.routes {
		if url != excluded && !registration.terminal {
			return true
		}
	}
	return false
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
	if s.firstReady != "" {
		s.startup = nil
	}
	if retired && !s.stopping && s.ctx.Err() == nil && s.observer != nil {
		s.observer(s.statusLocked())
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
		failures := make([]error, len(s.registrationErrors))
		for index, failure := range s.registrationErrors {
			failures[index] = failure
		}
		return errors.Join(failures...)
	}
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
