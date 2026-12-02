package relayset

type routeRegistration struct {
	state    RegistrationState
	terminal bool
}

func (r routeRegistration) failed() bool {
	return r.terminal || r.state == RegistrationRetrying
}

func (r routeRegistration) waitingAuthorization() bool {
	return !r.terminal && (r.state == RegistrationWaitingAuthorization || r.state == RegistrationNeedsUserAuthorization)
}

// SenderAvailability describes only admission through relays. Existing direct
// transfers have independent lifetimes and must never be inferred from this count.
type SenderAvailability struct {
	Available uint32
	Total     uint32
	EverReady bool
	Terminal  uint32
}

type SenderStatus struct {
	Availability          SenderAvailability
	AuthorizationRequired bool
}

// Status reads the owner's current state even when observations were dropped.
func (s *Sender) Status() SenderStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *Sender) statusLocked() SenderStatus {
	availability := SenderAvailability{Total: uint32(len(s.routes)), EverReady: s.everReady}
	var blocked uint32
	for _, route := range s.routes {
		switch {
		case route.terminal:
			availability.Terminal++
		case route.state == RegistrationAvailable:
			availability.Available++
		case route.state == RegistrationNeedsUserAuthorization:
			blocked++
		}
	}
	// A pending alternative can still publish without user action. Once a route
	// admitted the share, its outages belong to recovery rather than startup.
	return SenderStatus{Availability: availability, AuthorizationRequired: !availability.EverReady &&
		blocked > 0 && blocked+availability.Terminal == availability.Total}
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
	return s.transitionRegistrationLocked(url, registration, false)
}

func (s *Sender) transitionRegistrationLocked(url string, registration routeRegistration, retireIfOtherViable bool) func() {
	if current, exists := s.routes[url]; !exists || current == registration || current.terminal {
		return nil
	}
	s.routes[url] = registration
	s.everReady = s.everReady || registration.state == RegistrationAvailable
	notifyFallback := s.advanceStartupLocked(url, registration)
	if retireIfOtherViable {
		// Retire a share-incompatible route only while another non-terminal route
		// remains active (or was just promoted); keep it terminal when no viable
		// route remains so startup fails closed accurately.
		if _, stillSelected := s.routes[url]; stillSelected && s.hasOtherNonTerminalRouteLocked(url) {
			s.retireRouteLocked(url)
			if s.startup != nil {
				s.startup.dropActive(url)
			}
		}
	}
	s.notifyObserverLocked()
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

func (s *Sender) notifyObserverLocked() {
	if !s.stopping && s.ctx.Err() == nil && s.observer != nil {
		s.observer(s.statusLocked())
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
