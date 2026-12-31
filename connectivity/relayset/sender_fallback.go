package relayset

import (
	"context"
	"iter"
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
	routes       map[string]relayplan.Candidate
	active       []string
	standbyWaves [][]string
	suspended    map[string]routeRegistration
	limit        int
	dial         SenderFactory
	observe      func(Fallback)
	discover     func(context.Context) (relayplan.Candidate, bool)
	standbys     func(context.Context) iter.Seq[[]relayplan.Candidate]
}

type SenderStartup struct {
	Admissions        *NetworkAdmissions
	DiscoverCommunity func(context.Context) (relayplan.Candidate, bool)
	// The first batch is an immediate snapshot, even if empty. Later batches
	// are limited to verified results from this startup's discovery round.
	CommunityStandbys func(context.Context) iter.Seq[[]relayplan.Candidate]
	ObserveFallback   func(Fallback)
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
		active:   active,
		limit:    limit,
		routes:   make(map[string]relayplan.Candidate),
		dial:     dial,
		observe:  startup.ObserveFallback,
		discover: startup.DiscoverCommunity,
		standbys: startup.CommunityStandbys,
	}
	for _, c := range plan.NetworkCandidates() {
		fallback.routes[c.URL] = c
	}
	if !fallback.addStandbys(plan.Standby) {
		return nil, ErrConfig
	}
	return newSender(ctx, urls, fallback, dial, startup.Admissions)
}

func (f *startupFallback) addStandbys(candidates []relayplan.Candidate) bool {
	var waves [][]string
	for len(candidates) > 0 {
		tier := candidates[0].Tier()
		var wave []string
		for len(candidates) > 0 && candidates[0].Tier() == tier {
			wave = append(wave, candidates[0].URL)
			candidates = candidates[1:]
		}
		if len(wave) > f.limit {
			return false
		}
		waves = append(waves, wave)
	}
	// A verified referral gets its first attempt before displaced retries.
	i := len(f.standbyWaves)
	for i > 0 {
		url := f.standbyWaves[i-1][0]
		if _, paused := f.suspended[url]; !paused && f.routes[url].ServerRetryAt.IsZero() {
			break
		}
		i--
	}
	f.standbyWaves = slices.Insert(f.standbyWaves, i, waves...)
	return true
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
	if !registration.retryInFlight() && f.standbys != nil && s.cancelDiscovery == nil && s.needsCommunityReserveLocked(f, url) {
		s.lookupStandbysLocked(f)
	}
	return notify
}

func (s *Sender) releaseIdleStartupLocked() {
	if f := s.startup; f != nil && !f.hasPendingWork() && s.cancelDiscovery == nil {
		s.startup = nil
	}
}

func (f *startupFallback) hasPendingWork() bool {
	return len(f.standbyWaves) > 0 || f.standbys != nil
}

func (s *Sender) advanceWaveLocked(url string, allowZoneSubstitute bool) func() {
	f := s.startup
	if allowZoneSubstitute {
		if replacement := s.zoneSubstituteLocked(f, url); replacement != "" && s.commitWaveLocked(f, []string{replacement}, []string{url}) {
			return f.notification(FallbackReasonZoneSubstitute, []string{url}, []string{replacement})
		}
	}
	// Recheck spare capacity under the same lock. A slow registration in
	// the new wave may not produce another transition for a long time.
	var notifications []func()
	for len(f.standbyWaves) > 0 {
		added, retired, reason := s.nextWaveLocked(f, url)
		active := f.active
		if len(added) == 0 || !s.commitWaveLocked(f, added, retired) {
			break
		}
		if notify := f.notification(reason, active, added); notify != nil {
			notifications = append(notifications, notify)
		}
		url = ""
	}
	if len(notifications) == 0 {
		return nil
	}
	return func() {
		for _, notify := range notifications {
			notify()
		}
	}
}

func (s *Sender) nextWaveLocked(f *startupFallback, failed string) (added, retired []string, reason FallbackReason) {
	if len(f.active) == 0 {
		// An automatic plan can have only configured routes in its first wave.
		for _, reg := range s.routes {
			if !reg.canYield() {
				return nil, nil, ""
			}
		}
	}
	for _, wave := range f.standbyWaves {
		slots := f.fallbackSlots(failed, wave[0], s.routes)
		if slots == 0 {
			break
		}
		added, retired = s.selectWaveLocked(f, wave[:min(slots, len(wave))])
		if len(added) == 0 {
			// Another tier may recover sooner. Keep unstarted routes eligible
			// if a later refusal extends one of the selected deadlines.
			continue
		}
		return added, retired, FallbackReasonWaveFallback
	}
	return s.communityFallbackLocked(f)
}

// First attempts keep wave order, with limited parallelism for independent
// tiers. In-flight retries keep their slot through the election below.
func (f *startupFallback) fallbackSlots(failed, next string, registrations map[string]routeRegistration) int {
	spare := f.limit
	parallel := false
	for _, url := range f.active {
		reg := registrations[url]
		if reg.terminal {
			continue
		}
		spare--
		if reg.canYield() || reg.retryInFlight() {
			continue
		}
		if !canRaceFallback(f.routes[failed], f.routes[url], f.routes[next]) {
			return 0
		}
		parallel = true
	}
	if parallel {
		return spare
	}
	return f.limit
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

type startupPriority uint8

const (
	keepInFlight startupPriority = iota
	tryStandby
	awaitRetry
	awaitSource
	discardTerminal
)

type startupChoice struct {
	url      string
	priority startupPriority
	retry    relayplan.RetryPriority
	active   bool
}

// A fresh dialable standby gets its first attempt before any retry. Between
// waits, compare the actual schedules, even when only one has a server limit.
func compareStartupChoices(a, b startupChoice) int {
	if a.priority != b.priority {
		return int(a.priority) - int(b.priority)
	}
	return a.retry.Compare(b.retry)
}

func (s *Sender) startupChoiceLocked(f *startupFallback, url string) startupChoice {
	c := f.routes[url]
	c.ServerRetryAt = s.startupDeadline(c)
	reg, active := s.routes[url]
	suspended, paused := f.suspended[url]
	if paused {
		reg = suspended
	}
	choice := startupChoice{url: url, active: active}
	switch {
	case reg.terminal:
		choice.priority = discardTerminal
	case active && !reg.canYield():
		choice.priority = keepInFlight
	case !active && !paused && c.ServerRetryAt.IsZero():
		choice.priority = tryStandby
	case reg.state == RegistrationWaitingSource:
		choice.priority = awaitSource
	default:
		choice.priority = awaitRetry
		choice.retry = relayplan.RetryPriority{Source: c.Source, At: reg.retryAt}
		if c.ServerRetryAt.After(choice.retry.At) {
			choice.retry.At = c.ServerRetryAt
		}
	}
	return choice
}

func (s *Sender) selectWaveLocked(f *startupFallback, wave []string) (added, retired []string) {
	if len(f.active)+len(wave) <= f.limit {
		return slices.Clone(wave), nil
	}
	order := make([]startupChoice, 0, len(wave)+len(f.active))
	// Stable ties must keep the incumbent or the displaced wait would
	// immediately win its slot back.
	for _, url := range f.active {
		order = append(order, s.startupChoiceLocked(f, url))
	}
	for _, url := range wave {
		order = append(order, s.startupChoiceLocked(f, url))
	}
	return selectStartupChoices(order, f.limit)
}

func selectStartupChoices(order []startupChoice, limit int) (added, retired []string) {
	slices.SortStableFunc(order, compareStartupChoices)
	for i, choice := range order {
		switch {
		case i < limit && !choice.active:
			added = append(added, choice.url)
		case i >= limit && choice.active:
			retired = append(retired, choice.url)
		}
	}
	return added, retired
}

func (s *Sender) startupDeadline(c relayplan.Candidate) time.Time {
	if s.admissions == nil {
		return c.ServerRetryAt
	}
	if until := s.admissions.deadline(c); until.After(s.admissions.clock.Now()) {
		return until
	}
	return time.Time{}
}

// The only transition from standby to the link set. Parking a lifecycle
// preserves its delivery history, STOP ownership and existing wake source.
func (s *Sender) commitWaveLocked(f *startupFallback, added, retired []string) bool {
	if s.admissions != nil && !s.admissions.suspend(retired) {
		return false
	}
	f.removeStandbys(added)
	for _, url := range retired {
		reg := s.routes[url]
		if s.admissions == nil || reg.terminal || reg.waitingAuthorization() || reg.state == registrationProbeDeferred {
			s.retireRouteLocked(url)
			continue
		}
		if f.suspended == nil {
			f.suspended = make(map[string]routeRegistration)
		}
		f.suspended[url] = reg
		delete(s.routes, url)
		f.standbyWaves = append(f.standbyWaves, []string{url})
	}
	// Preserve plan order when replacing a zone or borrowing a login slot.
	active := make([]string, 0, f.limit)
	remaining := added
	for _, url := range f.active {
		if _, ok := s.routes[url]; ok {
			active = append(active, url)
		} else if len(remaining) > 0 {
			active = append(active, remaining[0])
			remaining = remaining[1:]
		}
	}
	active = append(active, remaining...)
	f.active = active
	for _, url := range added {
		if reg, ok := f.suspended[url]; ok {
			delete(f.suspended, url)
			s.routes[url] = reg
			s.admissions.resume(url)
		} else {
			s.startLocked(url, f.dial)
		}
	}
	return true
}

func (f *startupFallback) removeStandbys(added []string) {
	for i, wave := range f.standbyWaves {
		f.standbyWaves[i] = slices.DeleteFunc(wave, func(url string) bool {
			return slices.Contains(added, url)
		})
	}
	f.standbyWaves = slices.DeleteFunc(f.standbyWaves, func(wave []string) bool { return len(wave) == 0 })
}

// A same-zone substitution can precede the next wave, but only for a
// fresh, dialable official alternate. Displaced waits keep their priority.
func (s *Sender) zoneSubstituteLocked(f *startupFallback, failed string) string {
	c := f.routes[failed]
	if c.Source != relayplan.Official || c.Canary || c.Zone == "" {
		return ""
	}
	for _, wave := range f.standbyWaves {
		for _, url := range wave {
			other := f.routes[url]
			if other.Source == relayplan.Official && !other.Canary && other.Zone == c.Zone && s.startupChoiceLocked(f, url).priority == tryStandby {
				return url
			}
		}
	}
	return ""
}

// A shared official authorization wait permits one new community attempt
// at a time. Only redundant login slots can be lent to verified peers.
func (f *startupFallback) communityOpportunity(registrations map[string]routeRegistration) (reason FallbackReason, borrow bool) {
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
	reason, borrow := f.communityOpportunity(s.routes)
	if reason == "" {
		return nil, nil, ""
	}
	var best startupChoice
	for _, wave := range f.standbyWaves {
		for _, url := range wave {
			c := f.routes[url]
			if c.Source != relayplan.Community || (borrow || reason == FallbackReasonDiscovery) && !c.Verified {
				continue
			}
			choice := s.startupChoiceLocked(f, url)
			if choice.priority != tryStandby && (reason != FallbackReasonOfficialAuthWait || !s.loginRetryLocked(f, choice)) {
				continue
			}
			if best.url == "" || compareStartupChoices(choice, best) < 0 {
				best = choice
			}
		}
	}
	if best.url == "" {
		return nil, nil, ""
	}
	if borrow {
		// Retain the highest-ranked official routes for a concurrent login.
		return []string{best.url}, []string{f.active[len(f.active)-1]}, reason
	}
	added, retired = s.selectWaveLocked(f, []string{best.url})
	return added, retired, reason
}

// A cached cooldown alone must not turn a login prompt into an idle wait.
// Once this share is already retrying, an earlier verified deadline can
// shorten that wait. A displaced lifecycle always keeps its own retry.
func (s *Sender) loginRetryLocked(f *startupFallback, candidate startupChoice) bool {
	if candidate.priority != awaitRetry {
		return false
	}
	if _, paused := f.suspended[candidate.url]; paused {
		return true
	}
	if !f.routes[candidate.url].Verified {
		return false
	}
	for _, url := range f.active {
		current := s.startupChoiceLocked(f, url)
		if current.priority == awaitRetry && compareStartupChoices(candidate, current) < 0 {
			return true
		}
	}
	return false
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
