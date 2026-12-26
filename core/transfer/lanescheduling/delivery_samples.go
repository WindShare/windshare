package lanescheduling

import "time"

const (
	receiveAhead        = 250 * time.Millisecond
	receiveSampleWindow = 250 * time.Millisecond
	receiveSampleWeight = 0.25
)

// A physical lane shares one service clock even when responses interleave.
type deliverySamples struct {
	baseDelay    time.Duration
	response     time.Duration
	firstCredit  float64
	largestFirst uint64
	largestAt    time.Time
	lastReceipt  time.Time
	lastService  time.Time
	rate         float64
	since        time.Time
	bytes        uint64
}

func (s *deliverySamples) lifetime() time.Duration {
	return max(EvidenceLifetime, 2*s.baseDelay)
}

func (s *deliverySamples) evidence(now time.Time) DeliveryEvidence {
	if s.lastReceipt.IsZero() {
		return DeliveryUnknown
	}
	stale := now.Sub(s.lastReceipt) > s.lifetime()
	// Tiny files may keep the lane alive without confirming its last rate.
	if s.lastService.IsZero() || (!s.lastReceipt.Equal(s.lastService) && now.Sub(s.lastService) > s.lifetime()) {
		if stale {
			return DeliveryStaleLatency
		}
		return DeliveryLatency
	}
	if stale {
		return DeliveryStale
	}
	return DeliveryRecent
}

func (s *deliverySamples) aheadBytes(streaming bool) float64 {
	if s.lastService.IsZero() {
		return s.firstCredit
	}
	// Keep the stream supplied across fragment bursts. Between responses
	// a historical rate alone only justifies one extra interval of slack.
	slack := receiveAhead
	if !streaming {
		slack = min(s.baseDelay, slack)
	}
	return s.rate * (s.baseDelay + slack).Seconds()
}

func (s *deliverySamples) first(now, started time.Time, bytes uint64, receiving bool) {
	delay := max(MinimumSampleTime, now.Sub(started))
	// The minimum avoids counting contention as pipeline capacity. Until
	// service is measurable, price replies at their recent observed latency.
	if s.baseDelay == 0 || delay < s.baseDelay {
		s.baseDelay = delay
	}
	if s.response == 0 {
		s.response = delay
	} else {
		s.response += time.Duration(receiveSampleWeight * float64(delay-s.response))
	}
	if bytes >= s.largestFirst || now.Sub(s.largestAt) > s.lifetime() {
		s.largestFirst, s.largestAt = bytes, now
	}
	if now.Sub(s.lastService) > s.lifetime() {
		s.lastService = time.Time{}
	}
	// First receipt grants only local admission credit. It cannot price
	// unrelated payloads or turn concurrent first replies into a stream.
	s.firstCredit = float64(bytes) * (s.baseDelay + receiveAhead).Seconds() / delay.Seconds()
	if !receiving || s.lastReceipt.IsZero() {
		s.since, s.bytes = now, 0
	}
	s.lastReceipt = now
}

func (s *deliverySamples) continuation(now time.Time, bytes uint64) {
	s.lastReceipt = now
	s.bytes += bytes
	elapsed := now.Sub(s.since)
	// Coalesced callbacks provide bytes but no measurable time interval.
	if elapsed < MinimumSampleTime {
		return
	}
	observed := float64(s.bytes) / elapsed.Seconds()
	if s.lastService.IsZero() || now.Sub(s.lastService) > s.lifetime() || observed < s.rate {
		s.rate = observed
	} else {
		s.rate += receiveSampleWeight * (observed - s.rate)
	}
	s.lastService = now
	if elapsed >= receiveSampleWindow {
		s.since, s.bytes = now, 0
	}
}
