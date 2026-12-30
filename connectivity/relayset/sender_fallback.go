package relayset

import (
	"context"
	"slices"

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
	routes                 map[string]relayplan.Candidate
	active                 []string
	standbyWaves           [][]string
	pendingInitialAttempts map[string]struct{}
	limit                  int
	dial                   SenderFactory
	observe                func(Fallback)
	discover               func(context.Context) (relayplan.Candidate, bool)

	// A verified peer borrowing a login-blocked slot gets a first attempt
	// before prompting. Its backoff must not hide the user's way forward.
	authorizationProbe string
}

type SenderStartup struct {
	DiscoverCommunity func(context.Context) (relayplan.Candidate, bool)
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
	if len(plan.Standby) == 0 && startup.DiscoverCommunity == nil {
		return NewSender(ctx, urls, dial)
	}
	limit := min(relayplan.MaximumNetworkCandidates, MaximumEndpoints-len(plan.Configured))
	if limit == 0 || len(active) == 0 && len(plan.Standby) != 0 || len(active) > limit {
		return nil, ErrConfig
	}
	fallback := &startupFallback{
		active:                 active,
		limit:                  limit,
		pendingInitialAttempts: make(map[string]struct{}, len(active)),
		routes:                 make(map[string]relayplan.Candidate),
		dial:                   dial,
		observe:                startup.ObserveFallback,
		discover:               startup.DiscoverCommunity,
	}
	for _, c := range plan.NetworkCandidates() {
		fallback.routes[c.URL] = c
	}
	for _, url := range active {
		fallback.pendingInitialAttempts[url] = struct{}{}
	}
	var wave []string
	var previous relayplan.Candidate
	for _, c := range plan.Standby {
		if len(wave) > 0 && c.Tier() != previous.Tier() {
			fallback.standbyWaves = append(fallback.standbyWaves, wave)
			wave = nil
		}
		wave = append(wave, c.URL)
		previous = c
	}
	if len(wave) > 0 {
		fallback.standbyWaves = append(fallback.standbyWaves, wave)
	}
	for _, group := range fallback.standbyWaves {
		if len(group) > limit {
			return nil, ErrConfig
		}
	}
	return newSender(ctx, urls, fallback, dial)
}

func (s *Sender) advanceStartupLocked(url string, registration routeRegistration, allowZoneSubstitute bool) func() {
	f := s.startup
	if f == nil || s.frozen || s.everReady || s.firstReady != "" || s.stopping || s.ctx.Err() != nil {
		return nil
	}
	defer s.releaseIdleStartupLocked()
	if registration.failed() {
		if notify, advanced := s.fallbackAfterFailureLocked(url, allowZoneSubstitute); advanced {
			return notify
		}
	} else if !registration.waitingAuthorization() {
		return nil
	}
	return s.communityDuringAuthorizationLocked(f)
}

func (s *Sender) releaseIdleStartupLocked() {
	if f := s.startup; f != nil && !f.hasPendingWork() && s.cancelDiscovery == nil {
		s.startup = nil
	}
}

func (f *startupFallback) hasPendingWork() bool {
	return len(f.standbyWaves) > 0 || f.authorizationProbe != ""
}

func (s *Sender) fallbackAfterFailureLocked(url string, allowZoneSubstitute bool) (func(), bool) {
	f := s.startup
	_, initial := f.pendingInitialAttempts[url]
	// A retry becoming terminal can free a slot even after its initial failure.
	if !initial && !s.routes[url].terminal {
		return nil, false
	}
	delete(f.pendingInitialAttempts, url)
	if initial && allowZoneSubstitute {
		if replacement := f.substitute(url); replacement != "" {
			s.replaceActiveLocked(f, url, replacement)
			return f.notification(FallbackReasonZoneSubstitute, []string{url}, []string{replacement}), true
		}
	}
	added := f.takeNextWave(url, s.routes)
	if len(added) == 0 {
		return nil, false
	}
	active := f.active
	s.startWaveLocked(f, added)
	return f.notification(FallbackReasonWaveFallback, active, added), true
}

func (f *startupFallback) takeNextWave(failed string, registrations map[string]routeRegistration) []string {
	if len(f.standbyWaves) == 0 {
		return nil
	}
	wave := f.standbyWaves[0]
	if len(f.pendingInitialAttempts) > 0 {
		slots := f.officialFallbackSlots(failed, wave[0], registrations)
		if slots == 0 {
			return nil
		}
		if slots < len(wave) {
			f.standbyWaves[0] = wave[slots:]
			return wave[:slots:slots]
		}
	}
	f.standbyWaves = f.standbyWaves[1:]
	return wave
}

// A supplemental community attempt can still publish independently. Once the
// official group has failed, let dialable official standbys use spare slots
// without displacing that attempt or any routes still capable of recovery.
func (f *startupFallback) officialFallbackSlots(failed, next string, registrations map[string]routeRegistration) int {
	candidate := f.routes[next]
	if f.routes[failed].Source != relayplan.Official || candidate.Source != relayplan.Official || !candidate.ServerRetryAt.IsZero() {
		return 0
	}
	for url := range f.pendingInitialAttempts {
		if f.routes[url].Source != relayplan.Community {
			return 0
		}
	}
	slots := f.limit - len(f.active)
	for _, url := range f.active {
		if registrations[url].terminal {
			slots++
		}
	}
	return slots
}

func (s *Sender) startWaveLocked(f *startupFallback, added []string) {
	// Free terminal routes first, then the lowest-ranked failed routes when the
	// link is full. Only the surviving candidates may reconnect after publication.
	drop := len(f.active) + len(added) - f.limit
	retire := func(url string) {
		s.retireRouteLocked(url)
		drop--
	}
	for _, previous := range f.active {
		if drop > 0 && s.routes[previous].terminal {
			retire(previous)
		}
	}
	for i := len(f.active) - 1; i >= 0 && drop > 0; i-- {
		if _, exists := s.routes[f.active[i]]; exists {
			retire(f.active[i])
		}
	}
	for _, standby := range added {
		s.startLocked(standby, f.dial)
	}
	if f.hasPendingWork() || s.cancelDiscovery != nil {
		var retained []string
		for _, url := range f.active {
			if _, ok := s.routes[url]; ok {
				retained = append(retained, url)
			}
		}
		f.active = slices.Concat(retained, added)
		for _, url := range added {
			f.pendingInitialAttempts[url] = struct{}{}
		}
	}
}

// Replace a failed active official zone while another route is still starting.
// The replacement is frozen into the link only if it was selected before
// admission. Official canaries and server-backoff routes stay reserved for
// standby waves until active routes fail.
func (f *startupFallback) substitute(failed string) string {
	c := f.routes[failed]
	if c.Source != relayplan.Official || c.Canary || c.Zone == "" {
		return ""
	}
	return f.takeStandby(func(other relayplan.Candidate) bool {
		return other.Source == relayplan.Official && !other.Canary && other.ServerRetryAt.IsZero() && other.Zone == c.Zone
	})
}

func (f *startupFallback) takeStandby(match func(relayplan.Candidate) bool) string {
	for i, wave := range f.standbyWaves {
		j := slices.IndexFunc(wave, func(url string) bool { return match(f.routes[url]) })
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
func (s *Sender) communityDuringAuthorizationLocked(f *startupFallback) func() {
	var waiting, needsUser int
	var replace string
	for _, url := range f.active {
		route := s.routes[url]
		if f.routes[url].Source == relayplan.Community {
			if !route.failed() {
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
		if !route.failed() {
			return nil
		}
	}
	if waiting == 0 {
		return nil
	}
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
	next := f.takeStandby(func(c relayplan.Candidate) bool { return c.Source == relayplan.Community })
	if next == "" {
		return nil
	}
	return s.startAlternativeLocked(f, replace, next, FallbackReasonOfficialAuthWait)
}

func (s *Sender) probeBeforeLoginLocked(f *startupFallback, replace string) func() {
	next := f.takeStandby(func(c relayplan.Candidate) bool {
		return c.Source == relayplan.Community && c.Verified && c.ServerRetryAt.IsZero()
	})
	if next != "" {
		f.authorizationProbe = next
		return s.startAlternativeLocked(f, replace, next, FallbackReasonOfficialAuthWait)
	}
	if replace == f.authorizationProbe {
		f.authorizationProbe = ""
		if s.routes[replace].state == RegistrationRetrying {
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
		f.pendingInitialAttempts[next] = struct{}{}
		s.startLocked(next, f.dial)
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
		if s.routes[url].failed() {
			return url
		}
	}
	return ""
}

func (s *Sender) replaceActiveLocked(f *startupFallback, old, next string) {
	s.retireRouteLocked(old)
	delete(f.pendingInitialAttempts, old)
	f.active[slices.Index(f.active, old)] = next
	f.pendingInitialAttempts[next] = struct{}{}
	s.startLocked(next, f.dial)
}

func (f *startupFallback) dropActive(url string) {
	delete(f.pendingInitialAttempts, url)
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
