package relayset

import (
	"context"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/relayplan"
)

type FallbackReason string

const (
	FallbackReasonZoneSubstitute   FallbackReason = "zone_substitute"
	FallbackReasonWaveFallback     FallbackReason = "wave_fallback"
	FallbackReasonOfficialAuthWait FallbackReason = "official_auth_wait"
	FallbackReasonDiscovery        FallbackReason = "community_discovery"
)

// Fallback records a pre-publication transition to the next eligible routes.
type Fallback struct {
	Reason FallbackReason
	Tier   relayplan.Tier
	Active []string
	Next   []string
}

// A standby wave belongs only to startup. Once any route is ready the link's
// candidates keep their independent retry and resume lifetimes.
type startupFallback struct {
	routes         map[string]relayplan.Candidate
	active         []string
	queue          []string
	limit          int
	dial           SenderFactory
	observe        func(Fallback)
	discover       func(context.Context) (relayplan.Candidate, bool)
	lookupStandbys func(context.Context) []relayplan.Candidate
}

type SenderStartup struct {
	Admissions        *NetworkAdmissions
	DiscoverCommunity func(context.Context) (relayplan.Candidate, bool)
	// One verified cache lookup when the initial routes cannot publish.
	CommunityStandbys func(context.Context) []relayplan.Candidate
	// ObserveFallback is called serially for each Sender, in the causal order
	// of the transitions that produced the fallbacks, without holding the
	// Sender lock. A fallback may be delivered by a goroutine other than the
	// one that produced it. The observer must return quickly: it must not
	// block or call back into SenderLifecycle.
	ObserveFallback func(Fallback)
}

func NewPlannedSender(ctx context.Context, plan relayplan.Plan, dial SenderFactory, startup *SenderStartup) (*Sender, error) {
	if startup == nil {
		startup = &SenderStartup{}
	}
	urls := make([]string, 0, len(plan.Configured)+len(plan.Network))
	for _, c := range plan.Configured {
		urls = append(urls, c.URL)
	}
	active := make([]string, 0, len(plan.Network))
	for _, c := range plan.Network {
		active = append(active, c.URL)
	}
	urls = append(urls, active...)
	if len(plan.Standby) == 0 && startup.DiscoverCommunity == nil && startup.CommunityStandbys == nil {
		return newSender(ctx, urls, nil, dial, startup.Admissions)
	}
	limit := min(relayplan.MaximumNetworkCandidates, MaximumEndpoints-len(plan.Configured))
	if limit == 0 || len(active) > limit {
		return nil, ErrConfig
	}
	fallback := &startupFallback{
		active:         active,
		limit:          limit,
		routes:         make(map[string]relayplan.Candidate),
		dial:           dial,
		observe:        startup.ObserveFallback,
		discover:       startup.DiscoverCommunity,
		lookupStandbys: startup.CommunityStandbys,
	}
	for _, c := range plan.NetworkCandidates() {
		fallback.routes[c.URL] = c
	}
	for _, c := range plan.Standby {
		fallback.queue = append(fallback.queue, c.URL)
	}
	return newSender(ctx, urls, fallback, dial, startup.Admissions)
}

func (s *Sender) advanceStartupLocked(url string, registration routeRegistration, allowZoneSubstitute bool) func() {
	f := s.startup
	if f == nil || !s.startupOpenLocked() {
		return nil
	}
	defer s.releaseIdleStartupLocked()
	if !registration.canYield() && !registration.waitingAuthorization() && !registration.retryInFlight() {
		return nil
	}
	notify := s.advanceWaveLocked(url, allowZoneSubstitute && registration.canYield())
	if f.lookupStandbys != nil && s.cancelDiscovery == nil && s.needsCommunityReserveLocked(f, url) {
		s.lookupCommunityLocked(f, f.lookupStandbys)
		f.lookupStandbys = nil
	}
	return notify
}

func (s *Sender) releaseIdleStartupLocked() {
	if f := s.startup; f != nil && len(f.queue) == 0 && f.lookupStandbys == nil && s.cancelDiscovery == nil {
		s.startup = nil
	}
}

func (s *Sender) advanceWaveLocked(failed string, allowZoneSubstitute bool) func() {
	f := s.startup
	if allowZoneSubstitute {
		if replacement := s.zoneSubstituteLocked(f, failed); replacement != "" {
			s.promoteLocked(f, []string{replacement}, []string{failed})
			return s.queueFallbacksLocked(f.notification(FallbackReasonZoneSubstitute, []string{failed}, []string{replacement}))
		}
	}
	var notifications []func()
	for len(f.queue) > 0 {
		added, retired, reason := s.nextWaveLocked(f, failed)
		if len(added) == 0 {
			break
		}
		notifications = append(notifications, f.notification(reason, f.active, added))
		s.promoteLocked(f, added, retired)
		failed = ""
	}
	return s.queueFallbacksLocked(notifications...)
}

// Fallbacks are produced under s.mu but reported outside it. Queue them in
// that order so a goroutine preempted before reporting its transition cannot
// be overtaken by one reporting a later transition. The returned function,
// if non-nil, must be called, and it must be called only after s.mu is
// released. When it returns, the caller's own events may not have been
// delivered yet because another active reporter may deliver them.
func (s *Sender) queueFallbacksLocked(notifications ...func()) func() {
	queued := false
	for _, notify := range notifications {
		if notify != nil {
			s.fallbackQueue = append(s.fallbackQueue, notify)
			queued = true
		}
	}
	if !queued {
		return nil
	}
	return s.deliverFallbacks
}

// Only one caller reports at a time, in queue order. Others return at once:
// the active reporter drains everything queued before it finishes.
func (s *Sender) deliverFallbacks() {
	s.mu.Lock()
	if s.deliveringFallbacks {
		s.mu.Unlock()
		return
	}
	s.deliveringFallbacks = true
	for {
		batch := s.fallbackQueue
		s.fallbackQueue = nil
		if len(batch) == 0 {
			s.deliveringFallbacks = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.notifyFallbacks(batch)
		s.mu.Lock()
	}
}

// Called without s.mu. An observer panic still propagates, but must not leave
// delivery permanently blocked if the caller recovers from it.
func (s *Sender) notifyFallbacks(batch []func()) {
	delivered := 0
	defer func() {
		if delivered == len(batch) {
			return
		}
		s.mu.Lock()
		// Do not retry the panicking notification. Preserve notifications that
		// have not run, ahead of any fallbacks queued during this batch.
		if remaining := batch[delivered+1:]; len(remaining) > 0 {
			s.fallbackQueue = append(remaining, s.fallbackQueue...)
		}
		s.deliveringFallbacks = false
		s.mu.Unlock()
	}()
	for delivered < len(batch) {
		batch[delivered]()
		delivered++
	}
}

func (s *Sender) nextWaveLocked(f *startupFallback, failed string) ([]string, []string, FallbackReason) {
	if len(f.active) == 0 {
		for _, reg := range s.routes {
			if !reg.canYield() {
				return nil, nil, ""
			}
		}
	}
	next := f.routes[f.queue[0]]
	spareOnly := !next.ServerRetryAt.IsZero()
	for _, url := range f.active {
		reg := s.routes[url]
		if reg.canYield() || reg.retryInFlight() {
			continue
		}
		if !canRaceFallback(f.routes[failed], f.routes[url], next) {
			return s.communityFallbackLocked(f)
		}
		spareOnly = true
	}
	width := 1
	for width < len(f.queue) && f.routes[f.queue[width]].Tier() == next.Tier() {
		width++
	}
	added, retired := s.fitStandbysLocked(f, f.queue[:width], spareOnly)
	return added, retired, FallbackReasonWaveFallback
}

func canRaceFallback(failed, pending, next relayplan.Candidate) bool {
	switch next.Source {
	case relayplan.Official:
		// A supplemental community attempt must not hold up official fallback.
		return failed.Source == relayplan.Official && pending.Source == relayplan.Community && next.ServerRetryAt.IsZero()
	case relayplan.Community:
		// The IP fallback already owns its slots. A verified reserve can
		// now race it without delaying either route.
		return pending.Tier() == relayplan.TierCommunityIPLiteral && next.Tier() == relayplan.TierCommunityNamed && next.Verified
	default:
		return false
	}
}

// Keep live handshakes. Use free slots and terminal routes first, then
// replace waiting routes from the tail of the plan. Retirements are final.
func (s *Sender) fitStandbysLocked(f *startupFallback, wave []string, spareOnly bool) (added, retired []string) {
	free := f.limit - len(f.active)
	for _, url := range f.active {
		if free >= len(wave) {
			break
		}
		if s.routes[url].terminal {
			retired = append(retired, url)
			free++
		}
	}
	if !spareOnly {
		for _, url := range slices.Backward(f.active) {
			if free >= len(wave) {
				break
			}
			if r := s.routes[url]; !r.terminal && r.canYield() {
				retired = append(retired, url)
				free++
			}
		}
	}
	return slices.Clone(wave[:min(len(wave), free)]), retired
}

func (s *Sender) promoteLocked(f *startupFallback, added, retired []string) {
	f.queue = slices.DeleteFunc(f.queue, func(url string) bool { return slices.Contains(added, url) })
	for i, old := range retired {
		s.retireRouteLocked(old)
		f.active[slices.Index(f.active, old)] = added[i]
	}
	f.active = append(f.active, added[len(retired):]...)
	for _, url := range added {
		s.startLocked(url, f.dial)
	}
}

func (s *Sender) standbyRetryAt(c relayplan.Candidate) time.Time {
	if s.admissions == nil {
		return c.ServerRetryAt
	}
	if until := s.admissions.deadline(c); until.After(s.admissions.clock.Now()) {
		return until
	}
	return time.Time{}
}

func (s *Sender) zoneSubstituteLocked(f *startupFallback, failed string) string {
	c := f.routes[failed]
	if c.Source == relayplan.Official && !c.Canary && c.Zone != "" {
		for _, url := range f.queue {
			other := f.routes[url]
			if other.Source == relayplan.Official && !other.Canary && other.Zone == c.Zone && s.standbyRetryAt(other).IsZero() {
				return url
			}
		}
	}
	return ""
}

// Keep a path open for sign-in. Only redundant login slots may be
// replaced by verified peers.
func (f *startupFallback) communityOpportunity(registrations map[string]routeRegistration) (reason FallbackReason, replaceLogin bool) {
	var waiting, needsUser int
	var officialPending, community bool
	for _, url := range f.active {
		reg := registrations[url]
		switch {
		case f.routes[url].Source == relayplan.Community:
			community = true
			if !reg.canYield() && !reg.retryInFlight() {
				return "", false
			}
		case reg.waitingAuthorization():
			waiting++
			if reg.state == RegistrationNeedsUserAuthorization {
				needsUser++
			}
		case !reg.canYield() && !reg.retryInFlight():
			officialPending = true
		}
	}
	switch {
	case waiting > 0 && !officialPending:
		return FallbackReasonOfficialAuthWait, needsUser == f.limit && needsUser > 1
	case officialPending && !community && len(f.active) == f.limit:
		// A verified supplement can replace a failed official while its
		// sibling is still handshaking, without starting a cold probe.
		return FallbackReasonDiscovery, false
	default:
		return "", false
	}
}

func (s *Sender) communityFallbackLocked(f *startupFallback) (added, retired []string, reason FallbackReason) {
	reason, replaceLogin := f.communityOpportunity(s.routes)
	if reason == "" {
		return nil, nil, ""
	}
	// A sleeping standby may shorten an existing wait, never create one
	// when login is required. Admissions owns the wait and rechecks it.
	var next time.Time
	var earlier string
	if reason == FallbackReasonOfficialAuthWait && s.admissions != nil {
		next = nextStartupRetry(s.routes)
	}
	for _, url := range f.queue {
		c := f.routes[url]
		if c.Source != relayplan.Community || (replaceLogin || reason == FallbackReasonDiscovery) && !c.Verified {
			continue
		}
		if until := s.standbyRetryAt(c); !until.IsZero() {
			if c.Verified && !next.IsZero() && until.Before(next) {
				earlier, next = url, until
			}
			continue
		}
		if replaceLogin {
			return []string{url}, []string{f.active[len(f.active)-1]}, reason
		}
		added, retired = s.fitStandbysLocked(f, []string{url}, false)
		return added, retired, reason
	}
	if earlier != "" {
		added, retired = s.fitStandbysLocked(f, []string{earlier}, true)
		return added, retired, reason
	}
	return nil, nil, ""
}

func (f *startupFallback) dropActive(url string) {
	if i := slices.Index(f.active, url); i >= 0 {
		f.active = slices.Delete(f.active, i, i+1)
	}
}

func (s *Sender) retireRouteLocked(url string) {
	delete(s.routes, url)
	if cancel := s.cancelRoute[url]; cancel != nil {
		cancel()
		delete(s.cancelRoute, url)
	}
}

func (f *startupFallback) notification(reason FallbackReason, active, added []string) func() {
	if f.observe == nil {
		return nil
	}
	var tier relayplan.Tier
	if len(added) > 0 {
		tier = f.routes[added[0]].Tier()
	}
	event := Fallback{Reason: reason, Tier: tier, Active: slices.Clone(active), Next: slices.Clone(added)}
	return func() { f.observe(event) }
}
