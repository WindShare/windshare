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

func ProbeDue(p *Performance, now time.Time) bool {
	return p.PendingBytes == 0 && (p.LastAttempt.IsZero() || now.Sub(p.LastAttempt) >= ProbeInterval)
}

// FrontierBudget bounds how long a measured stream may keep the frontier.
// The alternative's reservation cap is independent of its delivery pace.
func FrontierBudget(stream, alternative DeliveryLoad, bytes uint64) time.Duration {
	if stream.Evidence != DeliveryService {
		return 0
	}
	pace := alternative.pace
	if pace.secondsPerByte == 0 {
		// Without a timed comparison, protect only work that can start
		// without extra queueing. Receive credit alone permits a backlog.
		if EstimateQueue(stream) > stream.FirstReceiptDelay {
			return 0
		}
		// A coalesced pair shows concurrent delivery, but cannot time it.
		// Allow a trial by the no-progress deadline without inferring a rate.
		if alternative.overlap.bytes != 0 {
			return HedgeDelayFactor * ConservativeDuration(EstimateCompletion(alternative, bytes))
		}
		return HedgeDelayFactor * ConservativeDuration(EstimateForRanking(alternative, bytes))
	}
	// A single pair can guide selection for one evidence lifetime. Never
	// project a small reply into an unbounded wait or grant service credit.
	work := boundedEstimate(pace.secondsPerByte*float64(bytes), MinimumSampleTime)
	cost := deliveryCost{startup: alternative.FirstReceiptDelay, work: min(work, pace.horizon)}
	return cost.after(EstimateQueue(alternative))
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
		// A quick first receipt can rescue an unanswered request, but
		// cannot prove faster delivery than an already moving stream.
		if (alternative.Evidence.HasService() || progress.AwaitingFirstReceipt) &&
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
		// Spend the frontier's one trial only after a measured slowdown has
		// already cost two delivery intervals and still has that much left.
		interval := max(InitialBlockTime, alternativeDuration)
		if !alternative.Evidence.HasService() && progress.Remaining.Evidence == DeliveryService &&
			progress.RemainingBytes > 0 && progress.Elapsed >= HedgeDelayFactor*max(initial.Duration, interval) &&
			progress.Remaining.Duration > HedgeDelayFactor*interval {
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
