package lanescheduling

import "time"

const (
	receiveSampleWindow = 250 * time.Millisecond
	receiveSampleWeight = 0.25
	// Require half a fragment of timed payload across bursts. A single
	// framing-sized tail is too sensitive to callback scheduling.
	minimumFragmentFraction = 0.5
)

type timedResponse struct {
	ResponseSample
	started time.Time
	at      time.Time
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
	baseDelay           time.Duration
	recentDelay         time.Duration
	firstReceipt        ResponseSample
	run                 responseRun
	lastPair            time.Time
	replySecondsPerByte float64
	largest             timedResponse
	latest              timedResponse
	bytesSinceReply     uint64
	lastReceipt         time.Time
	lastService         time.Time
	rate                float64
	since               time.Time
	bytes               uint64
	minimumBytes        uint64
	tails               tailSamples
}

// Overlapping replies show the spacing between completions and how much
// later work prolonged a request. Neither observation is a service sample.
type responseRun struct {
	creditBytes, creditStep uint64
	spacing, extra          time.Duration
}

func (s *deliverySamples) lifetime() time.Duration {
	return max(EvidenceLifetime, 2*s.baseDelay)
}

func (s *deliverySamples) evidence(now time.Time) DeliveryEvidence {
	if s.lastReceipt.IsZero() {
		return DeliveryUnknown
	}
	stale := now.Sub(s.lastReceipt) > s.lifetime()
	// Fresh replies can outlive a service measurement. Once both are stale,
	// revalidate against the last actual rate, not a tiny reply's bootstrap cost.
	if s.lastService.IsZero() || (!stale && now.Sub(s.lastService) > s.lifetime()) {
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
	default:
		// Keep the observed startup of an incomplete reply separate from
		// the smoothed delay used for reservations and ordinary ranking.
		load.incompleteStartup = s.firstReceipt.Duration
	}
	if load.Evidence == DeliveryResponse && s.tails.bytes > 0 && now.Sub(s.tails.since) <= s.lifetime() {
		load.partial = partialService{
			bytesPerSecond:    s.tails.rate,
			firstReceiptDelay: s.baseDelay,
			fraction:          float64(s.tails.bytes) / float64(s.tails.target),
		}
	}
	if load.Evidence == DeliveryResponse && s.run.creditStep > 0 && now.Sub(s.latest.at) <= s.lifetime() {
		load.overlap = responseOverlap{base: s.baseDelay, extra: s.run.extra, bytes: s.latest.Bytes}
	}
	// Expiry must not make a slow idle path cheaper while a frontier waits
	// for credit. Only the final timed reply can price a stale revalidation.
	if (load.Evidence == DeliveryResponse && now.Sub(s.lastPair) <= s.lifetime()) ||
		(load.Evidence == DeliveryStaleResponse && s.run.creditStep > 0 && s.lastPair.Equal(s.lastReceipt)) {
		load.replySecondsPerByte = s.replySecondsPerByte
	}
	return load
}

func (s *deliverySamples) delivered(now, started, firstReceipt time.Time, bytes uint64) {
	duration := max(MinimumSampleTime, now.Sub(started))
	if started.Before(s.latest.at) && now.Sub(s.latest.at) <= s.lifetime() {
		s.run.creditStep = min(bytes, s.latest.Bytes)
		s.run.creditBytes += s.run.creditStep
		s.run.spacing = now.Sub(s.latest.at)
		s.run.extra = max(MinimumSampleTime, duration-s.latest.Duration)
		s.lastPair, s.replySecondsPerByte = now, 0
		// The entire reply must fall inside the interval and account for
		// all its payload. A third response can interleave without finishing.
		if firstReceipt.After(s.latest.at) && s.bytesSinceReply == bytes &&
			!started.Before(s.latest.started) && duration > s.latest.Duration && s.run.spacing >= MinimumSampleTime {
			s.replySecondsPerByte = s.run.spacing.Seconds() / float64(bytes)
		}
	} else {
		// An isolated reply ends overlap credit without erasing or
		// refreshing the last pair's independently timed evidence.
		s.run = responseRun{}
	}
	// A run of smaller files must not erase or renew the largest recent
	// complete sample. Even a coalesced burst has a measurable end-to-end cost.
	s.bytesSinceReply = 0
	s.latest = timedResponse{ResponseSample: ResponseSample{Bytes: bytes, Duration: duration}, started: started, at: now}
	if bytes >= s.largest.Bytes || now.Sub(s.largest.at) > s.lifetime() {
		s.largest = s.latest
	}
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
	s.firstReceipt = ResponseSample{Bytes: bytes, Duration: delay}
	if !receiving || s.lastReceipt.IsZero() {
		s.since, s.bytes = now, 0
		s.minimumBytes = uint64(float64(bytes) * minimumFragmentFraction)
	}
	s.recordReceipt(now, bytes)
}

func (s *deliverySamples) recordReceipt(now time.Time, bytes uint64) {
	s.lastReceipt = now
	s.bytesSinceReply += bytes
}

func (s *deliverySamples) continuation(now time.Time, bytes uint64, endOfBurst bool) {
	s.recordReceipt(now, bytes)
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
