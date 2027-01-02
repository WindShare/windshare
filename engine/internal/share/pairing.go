package share

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/pairing"
)

type PairingMode uint8

const (
	SinglePickup PairingMode = iota + 1
	ReusablePickup
)

const (
	singlePickupWindow   = 2 * time.Minute
	singleFailureLimit   = 3
	reusableFailureLimit = 10
)

type PairingPhase string

const (
	PairingRegistering PairingPhase = "registering"
	PairingActive      PairingPhase = "active"
	PairingConsumed    PairingPhase = "consumed"
	PairingConfirmed   PairingPhase = "confirmed"
	PairingUnconfirmed PairingPhase = "unconfirmed"
	PairingExhausted   PairingPhase = "exhausted"
	PairingExpired     PairingPhase = "expired"
	PairingClosed      PairingPhase = "closed"
	PairingFailed      PairingPhase = "registration_failed"
	PairingLost        PairingPhase = "lease_lost"
)

type DeliveryResult string

const (
	DeliveryConfirmed   DeliveryResult = "confirmed"
	DeliveryUnconfirmed DeliveryResult = "unconfirmed"
)

// Only stable categories cross into snapshots. Discovery and transport
// errors may contain addresses or other sensitive request details.
type PairingProblem string

const (
	PairingCapacity    PairingProblem = "busy"
	PairingDenied      PairingProblem = "denied"
	PairingUnsupported PairingProblem = "unsupported"
	PairingUnavailable PairingProblem = "unavailable"
)

// PairingStatus never carries a credential, including while registration is live.
type PairingStatus struct {
	Generation     uint64
	Mode           PairingMode
	Phase          PairingPhase
	Suspended      bool
	ExpiresAt      time.Time
	Failures       int
	RetryAt        time.Time
	Confirmed      uint64
	LastDelivery   DeliveryResult
	LastDeliveryAt time.Time
	Problem        PairingProblem
	IdleExpiresAt  time.Time
}

var ErrPairingBusy = errors.New("pairing: attempt capacity unavailable")

// An offer may bind exactly one lease. Only local handles cross asynchronous
// boundaries. The transport owns remote credentials and must prove continuity
// of the original lease before calling Resume.
type PairingOffer struct {
	owner      *Controller
	generation uint64
}

// The transport may request activation only once local authentication is
// ready. Until its acknowledgement the code remains private to the offer.
type PairingActivation struct{ offer PairingOffer }

type PairingLease struct {
	offer PairingOffer
	epoch uint64
}

// Owned by shareActivity.mu. Allocated only on an explicit request.
type pairingState struct {
	status     PairingStatus
	stopWorker context.CancelFunc
	leaseUntil time.Time
	epoch      uint64
	code       pairing.Code
	sender     pairing.Sender
	nextID     uint64
	attempts   map[uint64]*pickupAttempt
	trace      diagnostics.Sink
}

func (s *pairingState) event(reason string, attempt uint64) {
	if !s.trace.Enabled() {
		return
	}
	s.trace.Emit(diagnostics.New("share_pairing", diagnostics.Fields{
		"generation": diagnostics.Uint(s.status.Generation),
		"attempt_id": diagnostics.Uint(attempt),
		"phase":      diagnostics.Text(string(s.status.Phase)),
		"reusable":   diagnostics.Bool(s.status.Mode == ReusablePickup),
		"reason":     diagnostics.Text(reason),
		"failures":   diagnostics.Int(int64(s.status.Failures)),
		"in_flight":  diagnostics.Int(int64(len(s.attempts))),
	}))
}

func (s *pairingState) live() bool {
	return s.status.Phase == PairingActive || s.status.Phase == PairingConsumed
}

func (s *pairingState) retire(phase PairingPhase) {
	if s == nil || (!s.live() && s.status.Phase != PairingRegistering) {
		return
	}
	if s.stopWorker != nil {
		s.stopWorker()
		s.stopWorker = nil
	}
	s.sender.Destroy()
	s.sender = pairing.Sender{}
	s.code = pairing.Code{}
	for id := range s.attempts {
		s.drop(id)
	}
	s.attempts = nil
	s.status.Phase = phase
	s.status.Suspended = false
	s.status.RetryAt = time.Time{}
	s.event("retired", 0)
	s.trace = diagnostics.Sink{}
}

// BeginPairing is called after local mode/admission choices, before requesting
// a slot. A failed replacement must never bring back the previous generation.
func (c *Controller) BeginPairing(mode PairingMode) (PairingOffer, error) {
	if mode != SinglePickup && mode != ReusablePickup {
		return PairingOffer{}, ErrConfiguration
	}
	select {
	case <-c.readyDone:
		if c.readyErr != nil {
			return PairingOffer{}, pairing.ErrInactive
		}
	default:
		return PairingOffer{}, pairing.ErrInactive
	}
	// A valid link can exceed the portable frame budget. Refuse before
	// reserving a slot or asking a receiver to type an unusable code.
	plain, err := c.ready.Capability.EncodePortable()
	clear(plain)
	if err != nil {
		return PairingOffer{}, err
	}
	var offer PairingOffer
	err = c.activity.withPairing(func(a *shareActivity, _ time.Time) error {
		var previous pairing.Code
		generation := uint64(1)
		if prior := a.pairing; prior != nil {
			generation = prior.status.Generation + 1
			previous = prior.code
			prior.retire(PairingClosed)
		}
		a.pairing = &pairingState{
			status: PairingStatus{Generation: generation, Mode: mode, Phase: PairingRegistering},
			code:   previous, trace: a.control.Diagnostics,
		}
		a.pairing.event("requested", 0)
		offer = PairingOffer{c, generation}
		return nil
	})
	return offer, err
}

func (o PairingOffer) update(fn func(*pairingState, time.Time) error) error {
	if o.owner == nil {
		return pairing.ErrInactive
	}
	return o.owner.activity.withPairing(func(a *shareActivity, now time.Time) error {
		s := a.pairing
		if s == nil || s.status.Generation != o.generation {
			return pairing.ErrInactive
		}
		return fn(s, now)
	})
}

// Prepare claims a reserved slot once, then derives the password outside
// both lifecycle locks. No network wait should consume the pickup window.
func (o PairingOffer) Prepare(binding pairing.Context) (PairingActivation, error) {
	var previous pairing.Code
	err := o.update(func(s *pairingState, _ time.Time) error {
		if s.status.Phase != PairingRegistering || s.epoch != 0 {
			return pairing.ErrInactive
		}
		s.epoch = 1
		previous, s.code = s.code, pairing.Code{}
		return nil
	})
	if err != nil {
		return PairingActivation{}, err
	}
	code, err := pairing.NewCode(binding.Slot())
	for err == nil && code == previous {
		code, err = pairing.NewCode(binding.Slot())
	}
	if err != nil {
		o.RegistrationFailed(PairingUnavailable)
		return PairingActivation{}, err
	}
	sender, err := pairing.NewSender(binding, code)
	if err != nil {
		o.RegistrationFailed(PairingUnavailable)
		return PairingActivation{}, err
	}
	err = o.update(func(s *pairingState, _ time.Time) error {
		if s.status.Phase != PairingRegistering {
			return pairing.ErrInactive
		}
		s.sender, s.code = sender, code
		s.event("prepared", 0)
		return nil
	})
	if err != nil {
		sender.Destroy()
		return PairingActivation{}, err
	}
	return PairingActivation{o}, nil
}

// Activate accepts the service's live acknowledgement for this registration.
// Close, replacement and registration failure can all win while it is in flight.
func (p PairingActivation) Activate(ttl time.Duration) (PairingLease, error) {
	var lease PairingLease
	err := p.offer.update(func(s *pairingState, now time.Time) error {
		if s.status.Phase != PairingRegistering || ttl <= 0 {
			return pairing.ErrInactive
		}
		s.leaseUntil = now.Add(ttl)
		s.attempts = make(map[uint64]*pickupAttempt)
		s.status.Phase = PairingActive
		if s.status.Mode == SinglePickup {
			s.status.ExpiresAt = now.Add(singlePickupWindow)
		}
		lease = PairingLease{p.offer, s.epoch}
		s.event("activated", 0)
		return nil
	})
	return lease, err
}

func (o PairingOffer) RegistrationFailed(problem PairingProblem) {
	_ = o.update(func(s *pairingState, _ time.Time) error {
		if s.status.Phase == PairingRegistering {
			s.status.Problem = problem
			s.retire(PairingFailed)
		}
		return nil
	})
}

func (o PairingOffer) Close() {
	_ = o.update(func(s *pairingState, _ time.Time) error {
		s.retire(PairingClosed)
		return nil
	})
}

func (l PairingLease) update(fn func(*pairingState, time.Time) error) error {
	return l.offer.update(func(s *pairingState, now time.Time) error {
		if !s.live() || s.status.Suspended || s.epoch != l.epoch {
			return pairing.ErrInactive
		}
		return fn(s, now)
	})
}

func (l PairingLease) Code() pairing.Code {
	var code pairing.Code
	_ = l.update(func(s *pairingState, _ time.Time) error {
		code = s.code
		return nil
	})
	return code
}

func (l PairingLease) Suspend() {
	_ = l.update(func(s *pairingState, now time.Time) error {
		s.status.Suspended = true
		for id, attempt := range s.attempts {
			if attempt.phase != awaitingReceipt {
				s.cancel(id, now, "disconnected")
			}
		}
		s.event("disconnected", 0)
		return nil
	})
}

func (l PairingLease) Resume(ttl time.Duration) (PairingLease, error) {
	var resumed PairingLease
	err := l.offer.update(func(s *pairingState, now time.Time) error {
		if !s.live() || !s.status.Suspended || s.epoch != l.epoch || ttl <= 0 {
			return pairing.ErrInactive
		}
		s.leaseUntil = now.Add(ttl)
		s.epoch++
		s.status.Suspended = false
		resumed = PairingLease{l.offer, s.epoch}
		s.event("resumed", 0)
		return nil
	})
	return resumed, err
}
