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

type FrontierBasis string

const (
	ProtectMeasured FrontierBasis = "measured-startup"
	CompareOverlap  FrontierBasis = "overlap"
	CompareSpacing  FrontierBasis = "reply-spacing"
	ComparePrefix   FrontierBasis = "live-prefix"
)

// Only an evidenced comparison can override the ordinary ranking. A lone
// reply has no bulk forecast against an effectively idle measured stream.
type FrontierComparison struct {
	Basis          FrontierBasis
	Current, Trial time.Duration
}

func (c FrontierComparison) PreferCurrent(currentFactor, trialFactor float64) bool {
	return c.Basis == ProtectMeasured || (c.Basis != "" && Cost(c.Current, currentFactor) <= Cost(c.Trial, trialFactor))
}

func CompareFrontier(stream, alternative DeliveryLoad, bytes uint64) FrontierComparison {
	if !alternative.ExtrapolatesResponse(bytes) {
		return FrontierComparison{}
	}
	pace := alternative.replySecondsPerByte
	if stream.Evidence != DeliveryService {
		if pace == 0 || stream.Evidence != DeliveryResponse || stream.prefixSecondsPerByte == 0 {
			return FrontierComparison{}
		}
		// The prefix already includes startup and silence. Do not charge them twice.
		current := stream.projectPace(bytes, stream.prefixSecondsPerByte, 0)
		return FrontierComparison{ComparePrefix, current, alternative.trialDuration(bytes, pace)}
	}

	current := EstimateCompletion(stream, bytes).Duration
	if pace > 0 {
		return FrontierComparison{CompareSpacing, current, alternative.trialDuration(bytes, pace/trialRateHeadroom)}
	}
	// Live or partial delivery already has its own evidence in the ranking.
	if alternative.partial.bytesPerSecond > 0 || alternative.prefixSecondsPerByte > 0 {
		return FrontierComparison{}
	}
	queue := EstimateQueue(stream)
	if alternative.overlap.bytes == 0 {
		// A trial needs a head start. Expired small replies can make the
		// smoothed delay shorter than the only first fragment we still have.
		startup := max(alternative.FirstReceiptDelay, alternative.incompleteStartup)
		if queue <= max(stream.FirstReceiptDelay, startup) {
			return FrontierComparison{Basis: ProtectMeasured, Current: current}
		}
		return FrontierComparison{}
	}
	if queue > stream.FirstReceiptDelay {
		return FrontierComparison{}
	}
	// Concurrent replies without a usable interval warrant a trial only
	// if even the no-progress deadline would beat the measured stream.
	deadline := HedgeDelayFactor * ConservativeDuration(EstimateCompletion(alternative, bytes))
	return FrontierComparison{CompareOverlap, current, deadline}
}

func (load DeliveryLoad) trialDuration(bytes uint64, pace float64) time.Duration {
	return ConservativeDuration(DeliveryEstimate{load.Evidence, load.projectPace(bytes, pace, load.FirstReceiptDelay)})
}

type RescueReason string

const (
	RescueFasterDelivery   RescueReason = "faster-delivery"
	RescueNoProgress       RescueReason = "no-progress"
	RescueBootstrapOverdue RescueReason = "bootstrap-overdue"
	RescueForecastOverdue  RescueReason = "forecast-overdue"
)

func RescueDecision(progress DeliveryProgress, initial, alternative DeliveryEstimate) RescueReason {
	// Expiry increases the savings required to duplicate work. It cannot
	// restart the physical startup grace period while the primary trickles.
	if progress.Completed || progress.Elapsed < max(MinimumRescueDelay, alternative.Duration) {
		return ""
	}
	if alternative.Evidence == DeliveryUnknown {
		// A retired carrier can no longer realize its original queue forecast.
		deadline := alternative.Duration
		if !progress.CarrierRetired {
			deadline = max(initial.Duration, deadline)
		}
		if progress.Silent >= HedgeDelayFactor*deadline {
			return RescueBootstrapOverdue
		}
		return ""
	}

	cost := ConservativeDuration(alternative)
	measured := alternative.Evidence.HasService()
	// Earlier work draining on the same lane only defers latency-based races.
	// Even an exhausted payload can still be missing its terminal frame.
	if progress.RemainingBytes > 0 && (measured || progress.UnansweredFor >= cost) &&
		progress.Remaining.Duration > HedgeDelayFactor*cost {
		return RescueFasterDelivery
	}
	silence := HedgeDelayFactor * cost
	if !progress.CarrierRetired {
		silence = max(initial.Duration, silence)
	}
	if progress.Silent >= silence {
		return RescueNoProgress
	}

	// A missed bootstrap alone is normal on narrow links. Require measured
	// slow progress with most of the wait still ahead before a blind trial.
	if !measured && progress.Remaining.Evidence == DeliveryService && progress.RemainingBytes > 0 &&
		progress.Elapsed >= HedgeDelayFactor*max(initial.Duration, InitialBlockTime, cost) &&
		progress.Remaining.Duration > HedgeDelayFactor*progress.Elapsed {
		return RescueForecastOverdue
	}
	return ""
}
