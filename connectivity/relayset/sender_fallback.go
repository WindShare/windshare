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

	// A verified peer borrowing a login-blocked slot gets a first attempt
	// before prompting. Its backoff must not hide the user's way forward.
	authorizationProbe string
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
	if f == nil || s.frozen || s.everReady || s.firstReady != "" || s.stopping || s.ctx.Err() != nil {
		return nil
	}
	defer s.releaseIdleStartupLocked()
	var notify func()
	var advanced bool
	if registration.canYield() {
		notify, advanced = s.advanceWaveLocked(url, allowZoneSubstitute)
	} else if !registration.waitingAuthorization() {
		return nil
	}
	if !advanced {
		notify = s.communityFallbackLocked(f)
	}
	if f.standbys != nil && s.cancelDiscovery == nil && s.needsCommunityReserveLocked(f, url) {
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
	return len(f.standbyWaves) > 0 || f.authorizationProbe != "" || f.standbys != nil
}

func (s *Sender) advanceWaveLocked(url string, allowZoneSubstitute bool) (func(), bool) {
	f := s.startup
	if allowZoneSubstitute {
		if replacement := s.zoneSubstituteLocked(f, url); replacement != "" {
			s.replaceActiveLocked(f, url, replacement)
			return f.notification(FallbackReasonZoneSubstitute, []string{url}, []string{replacement}), true
		}
	}
	added, retired := s.takeNextWaveLocked(f, url)
	if len(added) == 0 {
		return nil, false
	}
	// Recheck spare capacity under the same lock. A slow registration in
	// the new wave may not produce another transition for a long time.
	var notifications []func()
	for len(added) > 0 {
		active := f.active
		s.startWaveLocked(f, added, retired)
		if notify := f.notification(FallbackReasonWaveFallback, active, added); notify != nil {
			notifications = append(notifications, notify)
		}
		added, retired = s.takeNextWaveLocked(f, "")
	}
	if len(notifications) == 0 {
		return nil, true
	}
	return func() {
		for _, notify := range notifications {
			notify()
		}
	}, true
}

func (s *Sender) takeNextWaveLocked(f *startupFallback, failed string) (added, retired []string) {
	if len(f.active) == 0 {
		// An automatic plan can have only configured routes in its first wave.
		for _, reg := range s.routes {
			if !reg.canYield() {
				return nil, nil
			}
		}
	}
	for i, wave := range f.standbyWaves {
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
		if len(added) == len(wave) {
			f.standbyWaves = slices.Delete(f.standbyWaves, i, i+1)
		} else {
			f.standbyWaves[i] = slices.DeleteFunc(wave, func(url string) bool { return slices.Contains(added, url) })
		}
		return added, retired
	}
	return nil, nil
}

// When all active routes yield, the next wave may replace them. While a
// handshake is in progress only terminal or unused slots are available.
func (f *startupFallback) fallbackSlots(failed, next string, registrations map[string]routeRegistration) int {
	spare := f.limit
	parallel := false
	for _, url := range f.active {
		reg := registrations[url]
		if reg.terminal {
			continue
		}
		spare--
		if reg.canYield() {
			continue
		}
		// A retry keeps its own slot but cannot regain first-attempt
		// priority over a standby that fits alongside it.
		if !reg.retryInFlight() && !canRaceFallback(f.routes[failed], f.routes[url], f.routes[next]) {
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
	slices.SortStableFunc(order, compareStartupChoices)
	for i, choice := range order {
		switch {
		case i < f.limit && !choice.active:
			added = append(added, choice.url)
		case i >= f.limit && choice.active:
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

func (s *Sender) startWaveLocked(f *startupFallback, added, retired []string) {
	for _, url := range retired {
		s.yieldRouteLocked(f, url)
	}
	for _, standby := range added {
		s.activateRouteLocked(f, standby)
	}
	if f.hasPendingWork() || s.cancelDiscovery != nil {
		var retained []string
		for _, url := range f.active {
			if _, ok := s.routes[url]; ok {
				retained = append(retained, url)
			}
		}
		f.active = slices.Concat(retained, added)
	}
}

// Selection owns wave slots. The endpoint owns the lifetime of a registration,
// including any ambiguous delivery and the eventual STOP. Never start a second
// lifecycle for the same identity just because a faster route took its slot.
func (s *Sender) yieldRouteLocked(f *startupFallback, url string) {
	reg := s.routes[url]
	waiting := reg.state.reportsFailedAttempt() || reg.state == RegistrationDeferred
	if !waiting || reg.terminal || s.admissions == nil || !s.admissions.setStandby(url, true) {
		s.retireRouteLocked(url)
		return
	}
	if f.suspended == nil {
		f.suspended = make(map[string]routeRegistration)
	}
	f.suspended[url] = reg
	delete(s.routes, url)
	c := f.routes[url]
	c.ServerRetryAt = s.startupDeadline(c)
	f.routes[url] = c
	f.standbyWaves = append(f.standbyWaves, []string{url})
}

func (s *Sender) activateRouteLocked(f *startupFallback, url string) {
	if reg, ok := f.suspended[url]; ok {
		delete(f.suspended, url)
		s.routes[url] = reg
		s.admissions.setStandby(url, false)
		return
	}
	s.startLocked(url, f.dial)
}

// Replace a failed active official zone while another route is still starting.
// The replacement is frozen into the link only if it was selected before
// admission. Official canaries and server-backoff routes stay reserved for
// standby waves until active routes fail.
func (s *Sender) zoneSubstituteLocked(f *startupFallback, failed string) string {
	c := f.routes[failed]
	if c.Source != relayplan.Official || c.Canary || c.Zone == "" {
		return ""
	}
	return f.takeStandby(func(other relayplan.Candidate) bool {
		return other.Source == relayplan.Official && !other.Canary && other.Zone == c.Zone && s.startupDeadline(other).IsZero()
	})
}

func (f *startupFallback) takeStandby(match func(relayplan.Candidate) bool) string {
	for i, wave := range f.standbyWaves {
		j := slices.IndexFunc(wave, func(url string) bool {
			_, paused := f.suspended[url]
			return !paused && match(f.routes[url])
		})
		if j < 0 {
			continue
		}
		next := wave[j]
		f.standbyWaves[i] = slices.Delete(wave, j, j+1)
		if len(f.standbyWaves[i]) == 0 {
			f.standbyWaves = slices.Delete(f.standbyWaves, i, i+1)
		}
		return next
	}
	return ""
}

// Discovery and registration changes can arrive in either order. Resolve the
// same standby choice before publishing any user-action status to the CLI.
func (s *Sender) communityFallbackLocked(f *startupFallback) func() {
	if len(f.standbyWaves) == 0 && f.authorizationProbe == "" {
		return nil
	}
	var waiting, needsUser int
	var officialPending bool
	var replace string
	for _, url := range f.active {
		route := s.routes[url]
		if f.routes[url].Source == relayplan.Community {
			if !route.canYield() {
				return nil
			}
			// Prefer retiring a terminal probe if multiple community routes are active.
			if replace == "" || route.terminal {
				replace = url
			}
			continue
		}
		if route.waitingAuthorization() {
			waiting++
			if route.state == RegistrationNeedsUserAuthorization {
				needsUser++
			}
			continue
		}
		if !route.canYield() {
			officialPending = true
		}
	}
	if !officialPending && waiting > 0 {
		return s.communityDuringAuthorizationLocked(f, replace, waiting, needsUser)
	}
	// A verified supplement can use a yielded official slot while the
	// other handshake continues. A second peer must wait for its wave.
	if replace != "" || len(f.active) < f.limit {
		return nil
	}
	replace = s.failedOfficialToRetireLocked(f)
	if replace == "" {
		return nil
	}
	next := s.takeVerifiedCommunityLocked(f)
	if next == "" {
		return nil
	}
	return s.startAlternativeLocked(f, replace, next, FallbackReasonDiscovery)
}

func (s *Sender) communityDuringAuthorizationLocked(f *startupFallback, replace string, waiting, needsUser int) func() {
	if needsUser == f.limit && needsUser > 1 {
		// All slots are blocked on the same user action. Preserve the
		// highest-ranked paths so login can still resume this share.
		return s.probeBeforeLoginLocked(f, f.active[len(f.active)-1])
	}
	if replace != "" && replace == f.authorizationProbe && needsUser == waiting {
		return s.probeBeforeLoginLocked(f, replace)
	}
	if replace == "" && len(f.active) >= f.limit {
		replace = s.failedOfficialToRetireLocked(f)
		if replace == "" {
			return nil
		}
	}
	next := f.takeStandby(func(c relayplan.Candidate) bool {
		return c.Source == relayplan.Community && s.startupDeadline(c).IsZero()
	})
	if next == "" {
		return nil
	}
	return s.startAlternativeLocked(f, replace, next, FallbackReasonOfficialAuthWait)
}

func (s *Sender) takeVerifiedCommunityLocked(f *startupFallback) string {
	return f.takeStandby(func(c relayplan.Candidate) bool {
		return c.Source == relayplan.Community && c.Verified && s.startupDeadline(c).IsZero()
	})
}

func (s *Sender) probeBeforeLoginLocked(f *startupFallback, replace string) func() {
	next := s.takeVerifiedCommunityLocked(f)
	if next != "" {
		f.authorizationProbe = next
		return s.startAlternativeLocked(f, replace, next, FallbackReasonOfficialAuthWait)
	}
	if replace == f.authorizationProbe {
		f.authorizationProbe = ""
		if !s.routes[replace].terminal && s.routes[replace].canYield() {
			s.retireRouteLocked(replace)
			f.dropActive(replace)
		}
	}
	return nil
}

func (s *Sender) startAlternativeLocked(f *startupFallback, replace, next string, reason FallbackReason) func() {
	before := slices.Clone(f.active)
	if replace != "" {
		s.replaceActiveLocked(f, replace, next)
	} else {
		f.active = append(f.active, next)
		s.activateRouteLocked(f, next)
	}
	return f.notification(reason, before, []string{next})
}

func (s *Sender) failedOfficialToRetireLocked(f *startupFallback) string {
	for _, url := range f.active {
		if s.routes[url].terminal {
			return url
		}
	}
	for _, url := range slices.Backward(f.active) {
		if s.routes[url].canYield() {
			return url
		}
	}
	return ""
}

func (s *Sender) replaceActiveLocked(f *startupFallback, old, next string) {
	s.yieldRouteLocked(f, old)
	f.active[slices.Index(f.active, old)] = next
	s.activateRouteLocked(f, next)
}

func (f *startupFallback) dropActive(url string) {
	if i := slices.Index(f.active, url); i >= 0 {
		f.active = slices.Delete(f.active, i, i+1)
	}
}

func (s *Sender) retireRouteLocked(url string) {
	if f := s.startup; f != nil && f.authorizationProbe == url {
		f.authorizationProbe = ""
	}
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
