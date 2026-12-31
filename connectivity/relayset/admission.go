package relayset

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
)

// AttemptControl limits individual handshakes, leaving retry clocks and resume
// authority with the endpoint. Waiting for capacity must not consume a dial timeout.
type AttemptControl interface {
	// Report each new server deadline, never contention for a dial slot.
	Begin(ctx context.Context, onDeferred func(time.Time)) (AttemptPermit, error)
	Unavailable()
}

// AttemptPermit tracks one in-flight handshake slot. ReleaseFailed records an
// actual handshake failure for in-share backup ranking, whereas Release frees
// the slot without penalizing the candidate (admitted, parked, auth wait, cancel).
type AttemptPermit interface {
	Admit() bool
	Release()
	ReleaseFailed()
}

const supplementalCommunityRegistrations = 1

// NetworkAdmissions reserves the official pair and one independent community
// admission within the remaining MaximumEndpoints budget, or up to the normal
// network target pair when the initial wave is community-only. Explicitly
// configured endpoints own their own registration lifetimes.
type NetworkAdmissions struct {
	mu              sync.Mutex
	configured      []relayplan.Candidate
	candidates      []relayplan.Candidate
	policy          relayplan.Policy
	states          []admissionState
	changed         chan struct{}
	primary         int
	remaining       int
	target          int
	communityTarget int
	inflight        int
	communityActive int
	active          int
	clock           Clock
	serverRetryAt   func(string) time.Time
	observe         func(Admission)
}

const (
	AdmissionAdmitted    = "admitted"
	AdmissionDeferred    = "deferred"
	AdmissionParked      = "parked"
	AdmissionUnavailable = "unavailable"
)

const (
	AdmissionReasonPrimary         = "primary"
	AdmissionReasonRetryAfter      = "retry_after"
	AdmissionReasonBackup          = "backup"
	AdmissionReasonCommunity       = "community"
	AdmissionReasonPermitReleased  = "permit_released"
	AdmissionReasonTargetReached   = "target_reached"
	AdmissionReasonBackupNotChosen = "backup_not_selected"
	AdmissionReasonPrimaryLost     = "primary_lost"
	AdmissionReasonBackupLost      = "backup_lost"
	AdmissionReasonCommunityLost   = "community_lost"
)

type Admission struct {
	Endpoint, Primary, State, Reason string
	Count                            int
}

func (a *NetworkAdmissions) Observe(observer func(Admission)) {
	a.mu.Lock()
	a.observe = observer
	a.mu.Unlock()
}

func (a *NetworkAdmissions) record(index int, state, reason string) {
	if a.observe == nil {
		return
	}
	primary := ""
	if a.primary >= 0 {
		primary = a.candidates[a.primary].URL
	}
	a.observe(Admission{Endpoint: a.candidates[index].URL, Primary: primary, State: state, Reason: reason, Count: a.totalActive()})
}

type candidateHealth uint8

const (
	candidateHealthInitial candidateHealth = iota
	candidateHealthFailed
	candidateHealthCleared
)

type admissionState struct {
	eligible, admitted bool
	standby            bool
	softUntil          time.Time
	health             candidateHealth
}
type admissionControl struct {
	owner *NetworkAdmissions
	index int
}
type admissionPermit struct {
	control   admissionControl
	completed bool
	released  bool
}

func NewNetworkAdmissions(plan relayplan.Plan, clock Clock, serverRetryAt func(string) time.Time) *NetworkAdmissions {
	if clock == nil {
		clock = SystemClock{}
	}
	remaining := max(0, MaximumEndpoints-len(plan.Configured))
	target := min(relayplan.TargetNetworkRegistrations, remaining)
	// Community routes stay a single supplemental registration alongside an
	// official initial wave, and scale up to the normal target pair when no
	// official routes are dialable in the initial wave (pure-community or
	// server-deferred official fallback).
	communityTarget := min(supplementalCommunityRegistrations, remaining)
	if !slices.ContainsFunc(plan.Network, func(c relayplan.Candidate) bool { return c.Source != relayplan.Community }) {
		communityTarget = target
	}
	candidates := plan.NetworkCandidates()
	a := &NetworkAdmissions{clock: clock, serverRetryAt: serverRetryAt, candidates: candidates, configured: plan.Configured, policy: plan.Policy,
		remaining: remaining, target: target, communityTarget: communityTarget,
		states: make([]admissionState, len(candidates)), changed: make(chan struct{}), primary: -1}
	// Only Begin can establish eligibility. A route that stops before dialing
	// must never occupy backup ranking.
	if !plan.Decision.CooldownFallback {
		// Only initial backups wait for a preferred primary. Promotion to a
		// fallback wave already establishes that the primary was unavailable.
		for i, candidate := range plan.Network {
			a.states[i].softUntil = candidate.CooldownUntil
		}
	}
	return a
}

func (a *NetworkAdmissions) Control(url string) AttemptControl {
	candidate, index := a.route(url)
	if index >= 0 {
		return admissionControl{owner: a, index: index}
	}
	if candidate.URL != "" {
		return configuredControl{owner: a, candidate: candidate}
	}
	return nil
}

// Only automatic candidates have a slot in the network election.
func (a *NetworkAdmissions) route(url string) (relayplan.Candidate, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.routeLocked(url)
}

func (a *NetworkAdmissions) routeLocked(url string) (relayplan.Candidate, int) {
	for i, candidate := range a.candidates {
		if candidate.URL == url {
			return candidate, i
		}
	}
	for _, candidate := range a.configured {
		if candidate.URL == url {
			return candidate, -1
		}
	}
	return relayplan.Candidate{}, -1
}

// A configured endpoint owns its registration. It shares only the server's
// deadline, never the network target, handshake slots or backup election.
type configuredControl struct {
	owner     *NetworkAdmissions
	candidate relayplan.Candidate
}

func (configuredControl) Unavailable() {}

func (c configuredControl) Begin(ctx context.Context, onDeferred func(time.Time)) (AttemptPermit, error) {
	a := c.owner
	var reported time.Time
	for ctx.Err() == nil {
		until := a.deadline(c.candidate)
		delay := until.Sub(a.clock.Now())
		if delay <= 0 {
			return nil, nil
		}
		if onDeferred != nil && until.After(reported) {
			reported = until
			onDeferred(until)
			continue
		}
		if err := a.clock.Wait(ctx, delay, nil); err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

func (a *NetworkAdmissions) deadline(candidate relayplan.Candidate) time.Time {
	until := candidate.ServerRetryAt
	if a.serverRetryAt != nil {
		if latest := a.serverRetryAt(candidate.Identity); latest.After(until) {
			until = latest
		}
	}
	return until
}

// Referred peers obey the same permits and server deadlines as planned ones.
func (a *NetworkAdmissions) BindCommunity(c relayplan.Candidate) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.candidates = append(a.candidates, c)
	a.states = append(a.states, admissionState{softUntil: c.CooldownUntil})
}

// A deadline may expire between the sender's snapshot and Begin. Claim the
// whole substitution or leave it alone. A permit won by Begin is irrevocable.
func (a *NetworkAdmissions) suspend(urls []string) bool {
	if len(urls) == 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, url := range urls {
		_, index := a.routeLocked(url)
		if index < 0 || a.states[index].admitted || a.states[index].eligible {
			return false
		}
	}
	for _, url := range urls {
		_, index := a.routeLocked(url)
		a.states[index].standby = true
	}
	a.notify()
	return true
}

func (a *NetworkAdmissions) resume(url string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, index := a.routeLocked(url)
	a.states[index].standby = false
	a.notify()
}

func (c admissionControl) Begin(ctx context.Context, onDeferred func(time.Time)) (AttemptPermit, error) {
	a := c.owner
	var reported time.Time
	a.mu.Lock()
	for {
		// Discovery can extend the state slice while this attempt sleeps.
		state := &a.states[c.index]
		if err := ctx.Err(); err != nil {
			a.states[c.index].eligible = false
			a.notify()
			a.mu.Unlock()
			return nil, err
		}
		// Another share may receive an HTTP deadline after this link is frozen.
		// Recheck at admission, before spending a dial slot or reserving a ticket.
		server := a.deadline(a.candidates[c.index])
		now := a.clock.Now()
		delay := max(state.softUntil.Sub(now), server.Sub(now))
		if eligible := !state.standby && delay <= 0; state.eligible != eligible {
			state.eligible = eligible
			a.notify()
		}
		if state.eligible && a.canAdmit(c.index) && a.inflight < relayplan.MaximumConcurrentAttempts {
			a.inflight++
			a.mu.Unlock()
			return &admissionPermit{control: c}, nil
		}
		if onDeferred != nil && server.After(now) && server.After(reported) {
			// Promotion may cancel this route or change the admission set. Recheck
			// both the deadline and capacity after calling out without the lock.
			a.record(c.index, AdmissionDeferred, AdmissionReasonRetryAfter)
			a.mu.Unlock()
			reported = server
			onDeferred(server)
			a.mu.Lock()
			continue
		}
		changed := a.changed
		a.mu.Unlock()
		var err error
		if delay > 0 {
			err = a.clock.Wait(ctx, delay, changed)
		} else {
			select {
			case <-ctx.Done():
			case <-changed:
			}
		}
		a.mu.Lock()
		if err != nil {
			a.states[c.index].eligible = false
			a.notify()
			a.mu.Unlock()
			return nil, err
		}
	}
}

func (c admissionControl) Unavailable() {
	a := c.owner
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.states[c.index].admitted {
		return
	}
	a.states[c.index].admitted = false
	if a.candidates[c.index].Source == relayplan.Community {
		a.communityActive--
		a.record(c.index, AdmissionUnavailable, AdmissionReasonCommunityLost)
		a.notify()
		return
	}
	a.active--
	reason := AdmissionReasonBackupLost
	if a.primary == c.index {
		reason = AdmissionReasonPrimaryLost
		a.releaseSoftCooldown()
		a.primary = -1
		for i, state := range a.states {
			if state.admitted && a.candidates[i].Source != relayplan.Community {
				a.primary = i
				break
			}
		}
	}
	a.record(c.index, AdmissionUnavailable, reason)
	a.notify()
}

func (p *admissionPermit) Admit() bool {
	a, index := p.control.owner, p.control.index
	a.mu.Lock()
	defer a.mu.Unlock()
	if p.released {
		a.record(index, AdmissionParked, AdmissionReasonPermitReleased)
		return false
	}
	p.completed = true
	// Completing a handshake proves current reachability before backup ranking,
	// even if the connection ends up parked.
	a.states[index].health = candidateHealthCleared
	if a.candidates[index].Source == relayplan.Community {
		if !a.canAdmit(index) {
			a.record(index, AdmissionParked, AdmissionReasonTargetReached)
			return false
		}
		a.communityActive++
		a.states[index].admitted = true
		a.record(index, AdmissionAdmitted, AdmissionReasonCommunity)
		a.notify()
		return true
	}
	if a.active >= a.target || a.totalActive() >= a.remaining {
		a.record(index, AdmissionParked, AdmissionReasonTargetReached)
		return false
	}
	if a.primary >= 0 && a.backup() != index {
		a.record(index, AdmissionParked, AdmissionReasonBackupNotChosen)
		return false
	}
	reason := AdmissionReasonBackup
	if a.primary < 0 {
		a.primary = index
		reason = AdmissionReasonPrimary
	}
	a.states[index].admitted = true
	a.active++
	a.record(index, AdmissionAdmitted, reason)
	a.notify()
	return true
}

func (p *admissionPermit) Release() { p.release(false) }

func (p *admissionPermit) ReleaseFailed() { p.release(true) }

func (p *admissionPermit) release(failed bool) {
	a, index := p.control.owner, p.control.index
	a.mu.Lock()
	defer a.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	a.inflight--
	if !a.states[index].admitted {
		if failed && !p.completed {
			a.states[index].health = candidateHealthFailed
		}
		// Community admissions are isolated from the official pair, so a failed
		// or parked community attempt must not thaw a soft-cooled official backup.
		if a.candidates[index].Source != relayplan.Community {
			a.releaseSoftCooldown()
		}
	}
	a.states[index].eligible = false
	a.notify()
}

// A failed, unauthorized or lost primary frees its published backup to dial.
// Server deadlines still constrain that endpoint across all shares.
func (a *NetworkAdmissions) releaseSoftCooldown() {
	for i := range a.states {
		a.states[i].softUntil = time.Time{}
	}
}

// Backoff candidates stay ineligible while sleeping, and candidates whose
// handshake failed in this share lose priority once their retry clock wakes them.
func (a *NetworkAdmissions) backup() int {
	var candidates []relayplan.Candidate
	var indexes []int
	for i, state := range a.states {
		if state.eligible && !state.admitted && a.candidates[i].Source != relayplan.Community {
			candidates = append(candidates, a.candidateForBackup(i))
			indexes = append(indexes, i)
		}
	}
	if len(candidates) == 0 {
		return -1
	}
	return indexes[relayplan.BackupIndex(a.candidates[a.primary], candidates, a.policy)]
}

func (a *NetworkAdmissions) candidateForBackup(index int) relayplan.Candidate {
	candidate := a.candidates[index]
	switch a.states[index].health {
	case candidateHealthFailed:
		return candidate.WithRegistrationFailure()
	case candidateHealthCleared:
		return candidate.WithoutRegistrationFailure()
	default:
		return candidate
	}
}

func (a *NetworkAdmissions) totalActive() int {
	return a.active + a.communityActive
}

func (a *NetworkAdmissions) canAdmit(index int) bool {
	if a.totalActive() >= a.remaining {
		return false
	}
	if a.candidates[index].Source == relayplan.Community {
		return a.communityActive < a.communityTarget
	}
	return a.active < a.target && (a.primary < 0 || a.backup() == index)
}

func (a *NetworkAdmissions) notify() { close(a.changed); a.changed = make(chan struct{}) }
