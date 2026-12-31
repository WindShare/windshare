package relayset

import (
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

type routeRegistration struct {
	state            RegistrationState
	scheduledRetryAt time.Time
	proxyProblem     proxyroute.Problem
	terminal         bool
	// A fresh pending notification ends a wait, but cannot erase a
	// registration failure already observed for this share.
	attemptFailed bool
}

func (r routeRegistration) canYield() bool {
	return r.terminal || r.state == RegistrationRetrying ||
		r.state == RegistrationDeferred || r.state == RegistrationWaitingSource
}

func (r routeRegistration) retryInFlight() bool {
	return r.state == RegistrationPending && r.attemptFailed
}

func (r routeRegistration) waitingAuthorization() bool {
	return !r.terminal && (r.state == RegistrationWaitingAuthorization || r.state == RegistrationNeedsUserAuthorization)
}

// A login or source slot can unblock independently. Only compare plans when
// every remaining automatic route has announced a rate-limited retry.
func nextStartupRetry(routes map[string]routeRegistration) time.Time {
	var next time.Time
	for _, r := range routes {
		if r.terminal || r.state == RegistrationNeedsUserAuthorization || r.state == RegistrationWaitingSource {
			continue
		}
		if r.scheduledRetryAt.IsZero() {
			return time.Time{}
		}
		if next.IsZero() || r.scheduledRetryAt.Before(next) {
			next = r.scheduledRetryAt
		}
	}
	return next
}

// SenderAvailability describes only admission through relays. Existing direct
// transfers have independent lifetimes and must never be inferred from this count.
type SenderAvailability struct {
	Available    uint32
	Total        uint32
	EverReady    bool
	Terminal     uint32
	ProxyProblem proxyroute.Problem
}

// AuthorizationAction describes user intervention for the whole startup.
// A particular relay may require credentials while another can still admit the share.
type AuthorizationAction uint8

const (
	NoAuthorizationAction AuthorizationAction = iota
	AuthorizationOptional
	AuthorizationRequired
)

type SenderStatus struct {
	Availability   SenderAvailability
	Authorization  AuthorizationAction
	StartupRetryAt time.Time
}

// Status reads the owner's current state even when observations were dropped.
func (s *Sender) Status() SenderStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *Sender) statusLocked() SenderStatus {
	availability := SenderAvailability{Total: uint32(len(s.routes)), EverReady: s.everReady}
	var blocked, quota, agreeing uint32
	var problem proxyroute.Problem
	var firstAttempt bool
	for _, route := range s.routes {
		switch {
		case route.terminal:
			availability.Terminal++
		case route.state == RegistrationAvailable:
			availability.Available++
		case route.state == RegistrationNeedsUserAuthorization:
			blocked++
		case route.state == RegistrationWaitingSource:
			quota++
		case route.scheduledRetryAt.IsZero() && !route.canYield() && !route.retryInFlight():
			firstAttempt = true
		}
		if !route.terminal && route.proxyProblem != "" && (problem == "" || problem == route.proxyProblem) {
			problem = route.proxyProblem
			agreeing++
		}
	}
	// Discovery can still supply an independent route. Never wait for it to
	// publish a link, but let it settle before blaming a shared proxy.
	remaining := availability.Total - availability.Terminal
	if agreeing > 0 && agreeing == remaining && availability.Available == 0 && (s.everReady || s.cancelDiscovery == nil) {
		availability.ProxyProblem = problem
	}
	status := SenderStatus{Availability: availability}
	if !s.startupOpenLocked() || s.startup != nil && s.startup.discover != nil {
		return status
	}
	if blocked > 0 {
		switch {
		case blocked+quota == remaining && s.cancelDiscovery == nil:
			status.Authorization = AuthorizationRequired
		case !firstAttempt || s.lastAuthorization == AuthorizationOptional:
			// Let a fresh handshake win silently. Once offered, keep login
			// available through subsequent dials so an open dialog stays usable.
			status.Authorization = AuthorizationOptional
		}
	}
	status.StartupRetryAt = nextStartupRetry(s.routes)
	return status
}

func (s *Sender) setRegistration(url string, registration routeRegistration) {
	s.mu.Lock()
	notifyFallback, _ := s.transitionRegistrationLocked(url, registration, false)
	s.mu.Unlock()
	if notifyFallback != nil {
		notifyFallback()
	}
}

func (s *Sender) transitionRegistrationLocked(url string, registration routeRegistration, shareIncompatible bool) (func(), bool) {
	current, exists := s.routes[url]
	registration.attemptFailed = current.attemptFailed || registration.state == RegistrationRetrying
	// A retry of the same failed dial provides no new evidence until it
	// finishes. Keep the notice stable across fast retries.
	if current.state == RegistrationRetrying && registration.state == RegistrationPending {
		registration.proxyProblem = current.proxyProblem
	}
	if !exists || current == registration || current.terminal {
		return nil, false
	}
	s.routes[url] = registration
	if current.state == registration.state && current.terminal == registration.terminal && current.scheduledRetryAt.Equal(registration.scheduledRetryAt) {
		// A change in diagnosis alone cannot advance the fallback wave.
		s.publishStatusLocked()
		return nil, false
	}
	s.everReady = s.everReady || registration.state == RegistrationAvailable
	notifyFallback := s.advanceStartupLocked(url, registration, !shareIncompatible && !current.canYield())
	retired := false
	// Only retire a share-incompatible route before publication freezes link
	// candidates, and only while another non-terminal route remains active (or
	// was just promoted). Once frozen, Total stays aligned with the published
	// link and late incompatible routes remain terminal without shrinking counts.
	if shareIncompatible && !s.frozen {
		if _, stillSelected := s.routes[url]; !stillSelected {
			retired = true
		} else if s.hasOtherNonTerminalRouteLocked(url) {
			s.retireRouteLocked(url)
			if s.startup != nil {
				s.startup.dropActive(url)
			}
			retired = true
		}
	}
	s.settleStartupLocked()
	return notifyFallback, retired
}

func (s *Sender) hasOtherNonTerminalRouteLocked(excluded string) bool {
	for url, registration := range s.routes {
		if url != excluded && !registration.terminal {
			return true
		}
	}
	return false
}

// Record transitions even before the engine subscribes. Reading Status or
// installing a different observer must not affect whether login stays offered.
func (s *Sender) publishStatusLocked() {
	if s.stopping || s.ctx.Err() != nil {
		return
	}
	status := s.statusLocked()
	s.lastAuthorization = status.Authorization
	if s.observer != nil {
		s.observer(status)
	}
}

// ObserveStatus delivers the current status immediately and subsequent
// aggregate transitions synchronously and in causal order while holding s.mu
// (and, on endpoint-driven transitions, the endpoint's registration lock).
// Holding the lock keeps transitions serialized and suppresses notifications
// atomically once StopRecovery runs. The callback must not block or reenter
// Sender (including via StopRecovery).
func (s *Sender) ObserveStatus(observer func(SenderStatus)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observer = observer
	if observer != nil {
		observer(s.statusLocked())
	}
}
