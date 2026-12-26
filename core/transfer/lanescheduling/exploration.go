package lanescheduling

import "time"

const (
	ProbeInterval      = 5 * time.Second
	MinimumRescueDelay = 10 * time.Millisecond
	HedgeDelayFactor   = 2
	MaximumSupplements = 2
)

type Purpose string

const (
	Content Purpose = "content"
	Probe   Purpose = "probe"
	Sample  Purpose = "sample"
	Rescue  Purpose = "rescue"
)

// Exploration grants at most one supplemental attempt per demand (enforced by
// the caller), and bounds concurrent duplicates across the entire lane set.
// Probes consume a separate time budget; idle paths need no content to stay open.
type Exploration struct {
	active    int
	probes    int
	lastProbe time.Time
}

func (e *Exploration) Acquire(purpose Purpose, now time.Time) bool {
	if !e.Available(purpose, now) {
		return false
	}
	if purpose == Probe || purpose == Sample {
		e.probes++
		e.lastProbe = now
	}
	e.active++
	return true
}

func (e *Exploration) Available(purpose Purpose, now time.Time) bool {
	if e.active >= MaximumSupplements {
		return false
	}
	if purpose == Probe || purpose == Sample {
		if e.probes != 0 || (purpose == Probe && !e.lastProbe.IsZero() && now.Sub(e.lastProbe) < ProbeInterval) {
			return false
		}
	}
	return true
}

func (e *Exploration) NextProbe() time.Time { return e.lastProbe.Add(ProbeInterval) }

func (e *Exploration) Release(purpose Purpose) {
	e.active--
	if purpose == Probe || purpose == Sample {
		e.probes--
	}
}

// ProbeAfter limits early retries to a measured primary's later read-ahead.
// The next output block could stall the reader before a slow trial is rescued.
func (w *ReceiveWindow) ProbeAfter(lastAttempt time.Time, primary DeliveryEvidence, distance, bytes uint64, now time.Time) time.Time {
	const nextOutputBlock = 1
	if primary == DeliveryService {
		if load := w.Load(now); load.Response.Bytes > 0 && load.ExtrapolatesResponse(bytes) {
			// Small replies have not tested bulk delivery.
			return time.Time{}
		}
		if distance > nextOutputBlock {
			return w.probeCooldownStart.Add(ProbeInterval)
		}
	}
	return lastAttempt.Add(ProbeInterval)
}

// A single interval can include scheduling jitter. Give the trial lane 50%
// rate headroom when comparing it with a measured stream.
const trialRateHeadroom = 1.5

// FrontierCosts compares a moving stream with a lane extrapolating small
// replies. Neither projection grants credit or changes the rescue forecast.
func FrontierCosts(stream, alternative DeliveryLoad, bytes uint64) (current, trial time.Duration) {
	pace := alternative.replySecondsPerByte
	if stream.Evidence == DeliveryService {
		current = EstimateCompletion(stream, bytes).Duration
		pace /= trialRateHeadroom
	} else {
		if pace == 0 || stream.Evidence != DeliveryResponse || stream.prefixSecondsPerByte == 0 {
			return 0, 0
		}
		// Charging startup again for every fragment is deliberately pessimistic.
		// It already gives the untested alternative the benefit of the doubt.
		current = boundedEstimate(EstimateQueue(stream).Seconds()+stream.prefixSecondsPerByte*float64(bytes), MinimumSampleTime)
	}
	if pace == 0 {
		// Without a timed comparison, protect only work that can start
		// without extra queueing. Receive credit alone permits a backlog.
		if EstimateQueue(stream) > stream.FirstReceiptDelay {
			return 0, 0
		}
		// A coalesced pair shows concurrent delivery, but cannot time it.
		// Allow a trial by the no-progress deadline without inferring a rate.
		if alternative.overlap.bytes != 0 {
			return current, HedgeDelayFactor * ConservativeDuration(EstimateCompletion(alternative, bytes))
		}
		return current, HedgeDelayFactor * ConservativeDuration(EstimateForRanking(alternative, bytes))
	}
	// Price pending payload at the same pace as the proposed block. A cold
	// reservation alone can hide an entire block on a busy trial lane.
	queue := max(EstimateQueue(alternative), boundedEstimate(pace*float64(alternative.RemainingBytes), 0))
	work := boundedEstimate(pace*float64(bytes), MinimumSampleTime)
	cost := deliveryCost{startup: alternative.FirstReceiptDelay, work: work}
	return current, ConservativeDuration(DeliveryEstimate{Evidence: alternative.Evidence, Duration: cost.after(queue)})
}

type RescueReason string

const (
	RescueFasterDelivery   RescueReason = "faster-delivery"
	RescueNoProgress       RescueReason = "no-progress"
	RescueBootstrapOverdue RescueReason = "bootstrap-overdue"
	RescueForecastOverdue  RescueReason = "forecast-overdue"
)

func RescueDecision(progress DeliveryProgress, initial, alternative DeliveryEstimate) RescueReason {
	if progress.Completed || progress.Elapsed < MinimumRescueDelay {
		return ""
	}
	alternativeDuration := ConservativeDuration(alternative)
	// A transient startup should get one alternative delivery interval before
	// paying for a duplicate request.
	if progress.Elapsed < alternativeDuration {
		return ""
	}
	if alternative.Evidence != DeliveryUnknown {
		// Once the plaintext byte budget is exhausted, only trailing wire framing
		// (such as OperationComplete) remains; avoid speculative speed hedges and
		// rely on the silence threshold below.
		// A pipeline still draining earlier work is not an unanswered lane.
		// The block's own silence deadline below remains independent of that traffic.
		if (alternative.Evidence.HasService() || progress.UnansweredFor >= alternativeDuration) &&
			progress.RemainingBytes > 0 && progress.Remaining.Duration > HedgeDelayFactor*alternativeDuration {
			return RescueFasterDelivery
		}
		// Silence can invalidate a frozen forecast; receiving bytes can keep a
		// healthy attempt alive even after that forecast has expired. Once the
		// primary carrier retires, its initial queue forecast can no longer
		// materialize, so only the surviving alternative bounds the silence wait.
		silenceThreshold := HedgeDelayFactor * alternativeDuration
		if !progress.CarrierRetired {
			silenceThreshold = max(initial.Duration, silenceThreshold)
		}
		if progress.Silent >= silenceThreshold {
			return RescueNoProgress
		}
		// A trickle can miss its forecast indefinitely without going silent.
		// A missed bootstrap estimate alone is normal on a narrow link.
		// Only try an unmeasured duplicate while most of the wait is ahead.
		interval := max(InitialBlockTime, alternativeDuration)
		if !alternative.Evidence.HasService() && progress.Remaining.Evidence == DeliveryService &&
			progress.RemainingBytes > 0 && progress.Elapsed >= HedgeDelayFactor*max(initial.Duration, interval) &&
			progress.Remaining.Duration > HedgeDelayFactor*progress.Elapsed {
			return RescueForecastOverdue
		}
		return ""
	}
	bootstrapBase := alternative.Duration
	if !progress.CarrierRetired {
		bootstrapBase = max(initial.Duration, bootstrapBase)
	}
	if progress.Silent >= HedgeDelayFactor*bootstrapBase {
		return RescueBootstrapOverdue
	}
	return ""
}
