package lanes

import (
	"time"

	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/downloadmetrics"
)

// BindDownloadMetrics is called before content activation, once per generation.
func (s *Set) BindDownloadMetrics(metrics *downloadmetrics.Metrics) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.downloadMetrics = metrics
	s.observeDownloadAvailabilityLocked()
}

func (s *Set) observeDownloadAvailabilityLocked() {
	if s.downloadMetrics == nil {
		return
	}
	direct := false
	for _, state := range s.lanes {
		if !state.retired && state.route == RouteDirect && s.contentSuspensions[state.identity.ID] == nil {
			direct = true
		}
	}
	s.downloadMetrics.Availability(direct)
}

func (s *Set) attestBlock(state *laneState, record records.BlockRecord) Block {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := downloadmetrics.Unknown
	if !state.retired && s.lanes[state.identity.ID] == state {
		switch state.route {
		case RouteDirect:
			route = downloadmetrics.Direct
		case RouteRelay:
			route = downloadmetrics.ApplicationRelay
		case RouteTURN:
			route = downloadmetrics.TURN
		}
	}
	return Block{BlockRecord: record, route: route}
}

// ContentActivity counts only selected authenticated block results. Open
// channels, discarded race losers and ciphertext never imply useful traffic.
// UsefulBytes accumulates across the session generation, while LastUsefulAt
// reflects only currently admitted lanes so retired or newly attached idle
// lanes cannot inherit stale delivery timestamps.
type ContentActivity struct {
	Route         Route
	UsefulBytes   uint64
	LastUsefulAt  time.Time
	AdmittedLanes uint32
}

func (s *Set) recordContentActivityLocked(state *laneState, bytes uint64) {
	if bytes == 0 {
		return
	}
	var incomplete bool
	saturatingLaneCounter(&s.routeUsefulBytes[state.route], bytes, &incomplete)
	state.lastUsefulAt = s.now()
}

func (s *Set) ContentActivity() []ContentActivity {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var activityByRoute [RouteTURN + 1]ContentActivity
	for route := RouteRelay; route <= RouteTURN; route++ {
		if useful := s.routeUsefulBytes[route]; useful != 0 {
			activityByRoute[route] = ContentActivity{Route: route, UsefulBytes: useful}
		}
	}
	for _, lane := range s.lanes {
		if lane.retired {
			continue
		}
		entry := &activityByRoute[lane.route]
		entry.Route = lane.route
		entry.AdmittedLanes++
		if lane.lastUsefulAt.After(entry.LastUsefulAt) {
			entry.LastUsefulAt = lane.lastUsefulAt
		}
	}
	result := make([]ContentActivity, 0, int(RouteTURN))
	for _, activity := range activityByRoute {
		if activity.UsefulBytes != 0 || activity.AdmittedLanes != 0 {
			result = append(result, activity)
		}
	}
	return result
}

// EstimateQueuedContent exposes scheduling evidence, not route permission. Control
// requests remain usable while a lane is suspended for content-only policy.
func (s *Set) EstimateQueuedContent(identity Identity) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.lanes[identity.ID]
	if state == nil || state.identity != identity || state.retired {
		return 0
	}
	return state.receive.EstimateQueue(s.now())
}

// HasDelivered reports whether this exact live lane incarnation has completed
// at least one authenticated block read. Connectivity uses it to confirm that a
// stall-recovered transport actually delivers content before resetting retries.
func (s *Set) HasDelivered(identity Identity) bool {
	if s == nil || identity.ID == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.lanes[identity.ID]
	return state != nil && state.identity == identity && !state.retired && state.performance.HasSuccessfulSample
}
