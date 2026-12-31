package relayset

import (
	"time"

	"github.com/windshare/windshare/connectivity/proxyroute"
)

type routeRegistration struct {
	state    RegistrationState
	retryAt  time.Time
	terminal bool
	// A fresh pending notification ends a wait, but cannot erase a
	// registration failure already observed for this share.
	attemptFailed bool
}

func (state RegistrationState) reportsFailedAttempt() bool {
	return state == RegistrationRetrying || state == RegistrationRetryAfter
}

func (r routeRegistration) canYield() bool {
	return r.terminal || r.state.reportsFailedAttempt() || r.state == registrationProbeDeferred ||
		r.state == RegistrationDeferred || r.state == RegistrationWaitingSource
}

func (r routeRegistration) retryInFlight() bool {
	return r.state == RegistrationPending && r.attemptFailed
}

func (r routeRegistration) waitingAuthorization() bool {
	return !r.terminal && (r.state == RegistrationWaitingAuthorization || r.state == RegistrationNeedsUserAuthorization)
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
	var blocked, quota, proxyAuth, proxyCertificate uint32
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
		case route.state == RegistrationProxyAuth:
			proxyAuth++
		case route.state == RegistrationProxyCertificate:
			proxyCertificate++
		case !route.canYield() && !route.retryInFlight():
			firstAttempt = true
		}
	}
	// A single rejected proxy must not interrupt an independent viable path.
	remaining := availability.Total - availability.Terminal
	switch {
	case proxyAuth > 0 && proxyAuth == remaining:
		availability.ProxyProblem = proxyroute.Authentication
	case proxyCertificate > 0 && proxyCertificate == remaining:
		availability.ProxyProblem = proxyroute.Certificate
	}
	status := SenderStatus{Availability: availability}
	if !s.startupOpenLocked() || s.awaitingDiscoverySnapshotLocked() {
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
	if s.admissions != nil && blocked < remaining && !firstAttempt {
		status.StartupRetryAt = s.admissions.startupRetryAt(s.routes)
	}
	return status
}

// Report the earliest server deadline only when it gates every automatic
// route. Signing in can unlock another route independently of this wait.
func (a *NetworkAdmissions) startupRetryAt(routes map[string]routeRegistration) time.Time {
	var earliest time.Time
	for url, route := range routes {
		if route.terminal || route.state == RegistrationNeedsUserAuthorization || route.state == RegistrationWaitingSource {
			continue
		}
		if !route.canYield() {
			return time.Time{}
		}
		candidate, _ := a.route(url)
		until := a.deadline(candidate)
		if !until.After(a.clock.Now()) {
			return time.Time{}
		}
		if route.retryAt.After(until) {
			until = route.retryAt
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}

func (s *Sender) setRegistration(url string, registration routeRegistration) {
	s.mu.Lock()
	notifyFallback := s.setRegistrationLocked(url, registration)
	s.mu.Unlock()
	if notifyFallback != nil {
		notifyFallback()
	}
}

func (s *Sender) setRegistrationLocked(url string, registration routeRegistration) func() {
	if f := s.startup; f != nil {
		if previous, ok := f.suspended[url]; ok {
			return s.updateSuspendedLocked(url, previous, registration)
		}
	}
	notifyFallback, _ := s.transitionRegistrationLocked(url, registration, false)
	return notifyFallback
}

// A source release or an early wake can change the winner without any
// transition on the selected endpoints. While the admission gate is closed,
// retain a real deadline so simultaneous timers keep the plan's tie-break.
func (s *Sender) updateSuspendedLocked(url string, previous, next routeRegistration) func() {
	if next.state == RegistrationPending {
		next.retryAt = s.admissions.clock.Now()
		if !previous.retryAt.IsZero() && previous.retryAt.Before(next.retryAt) {
			next.retryAt = previous.retryAt
		}
	}
	next.attemptFailed = previous.attemptFailed || next.state.reportsFailedAttempt()
	if !s.startupOpenLocked() || previous == next {
		return nil
	}
	s.startup.suspended[url] = next
	notify := s.advanceWaveLocked("", false)
	s.releaseIdleStartupLocked()
	s.publishStatusLocked()
	return notify
}

func (s *Sender) transitionRegistrationLocked(url string, registration routeRegistration, shareIncompatible bool) (func(), bool) {
	current, exists := s.routes[url]
	registration.attemptFailed = current.attemptFailed || registration.state.reportsFailedAttempt()
	if !exists || current == registration || current.terminal {
		return nil, false
	}
	s.routes[url] = registration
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
