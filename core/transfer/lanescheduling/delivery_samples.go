package lanescheduling

import "time"

const (
	receiveAhead        = 250 * time.Millisecond
	receiveSampleWindow = 250 * time.Millisecond
	receiveSampleWeight = 0.25
	// Require half a fragment of timed payload across bursts. A single
	// framing-sized tail is too sensitive to callback scheduling.
	minimumFragmentFraction = 0.5
)

type timedResponse struct {
	ResponseSample
	at time.Time
}

type tailSamples struct {
	since  time.Time
	bytes  uint64
	target uint64
	rate   float64
}

func (t *tailSamples) add(bytes uint64, rate float64) {
	// Weight independent intervals by payload. A delayed framing-sized
	// tail must not dominate the next substantial, well-timed burst.
	t.bytes += bytes
	t.rate += (rate - t.rate) * float64(bytes) / float64(t.bytes)
}

// A physical lane shares one service clock even when responses interleave.
type deliverySamples struct {
	baseDelay    time.Duration
	recentDelay  time.Duration
	firstCredit  float64
	largest      timedResponse
	latest       timedResponse
	lastReceipt  time.Time
	lastService  time.Time
	rate         float64
	since        time.Time
	bytes        uint64
	minimumBytes uint64
	tails        tailSamples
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
			return DeliveryStaleResponse
		}
		return DeliveryResponse
	}
	if stale {
		return DeliveryStaleService
	}
	return DeliveryService
}

func (s *deliverySamples) load(now time.Time) DeliveryLoad {
	load := DeliveryLoad{Evidence: s.evidence(now), FirstReceiptDelay: s.recentDelay}
	switch {
	case load.Evidence.HasService():
		load.FirstReceiptDelay, load.BytesPerSecond = s.baseDelay, s.rate
	case now.Sub(s.largest.at) <= s.lifetime():
		load.Response = s.largest.ResponseSample
	case s.latest.at.Equal(s.lastReceipt) || now.Sub(s.latest.at) <= s.lifetime():
		load.Response = s.latest.ResponseSample
	}
	if load.Evidence == DeliveryResponse && s.tails.bytes > 0 && now.Sub(s.tails.since) <= s.lifetime() {
		load.partial = partialService{
			bytesPerSecond:    s.tails.rate,
			firstReceiptDelay: s.baseDelay,
			fraction:          float64(s.tails.bytes) / float64(s.tails.target),
		}
	}
	return load
}

func (s *deliverySamples) delivered(now, started time.Time, bytes uint64) {
	// A run of smaller files must not erase or renew the largest recent
	// complete sample. Even a coalesced burst has a measurable end-to-end cost.
	s.latest = timedResponse{ResponseSample: ResponseSample{Bytes: bytes, Duration: max(MinimumSampleTime, now.Sub(started))}, at: now}
	if bytes >= s.largest.Bytes || now.Sub(s.largest.at) > s.lifetime() {
		s.largest = s.latest
	}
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
	if s.recentDelay == 0 {
		s.recentDelay = delay
	} else {
		s.recentDelay += time.Duration(receiveSampleWeight * float64(delay-s.recentDelay))
	}
	if now.Sub(s.lastService) > s.lifetime() {
		s.lastService = time.Time{}
	}
	// First receipt grants only local admission credit. It cannot price
	// unrelated payloads or turn concurrent first replies into a stream.
	s.firstCredit = float64(bytes) * (s.baseDelay + receiveAhead).Seconds() / delay.Seconds()
	if !receiving || s.lastReceipt.IsZero() {
		s.since, s.bytes = now, 0
		s.minimumBytes = uint64(float64(bytes) * minimumFragmentFraction)
	}
	s.lastReceipt = now
}

func (s *deliverySamples) continuation(now time.Time, bytes uint64, endOfBurst bool) {
	s.lastReceipt = now
	s.bytes += bytes
	elapsed := now.Sub(s.since)
	// Coalesced callbacks provide bytes but no measurable time interval.
	if elapsed < MinimumSampleTime {
		return
	}
	observed := float64(s.bytes) / elapsed.Seconds()
	if s.bytes < s.minimumBytes {
		// Only fold a finished interval once. Each new burst starts its
		// own clock after first receipt, excluding idle gaps and latency.
		if !endOfBurst {
			return
		}
		if s.tails.since.IsZero() || now.Sub(s.tails.since) > s.lifetime() {
			s.tails = tailSamples{since: now, target: s.minimumBytes}
		}
		s.tails.add(s.bytes, observed)
		if s.tails.bytes < s.tails.target {
			return
		}
		observed = s.tails.rate
	}
	s.tails = tailSamples{}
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
