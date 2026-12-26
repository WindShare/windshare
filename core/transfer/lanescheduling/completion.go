// Package lanescheduling implements the Go receiver's local delivery policy.
// Forecasts, read-ahead admission and rescue timing can evolve independently of
// other receivers; they grant no content authenticity or resumable progress.
package lanescheduling

import "time"

const (
	InitialBlockTime        = 250 * time.Millisecond
	MinimumSampleTime       = time.Millisecond
	EvidenceLifetime        = time.Second
	MaximumEstimate         = time.Hour
	RelayCostFactor         = 1.1
	StaleEvidenceCostFactor = 2
)

type DeliveryEvidence string

const (
	DeliveryUnknown       DeliveryEvidence = "unknown"
	DeliveryResponse      DeliveryEvidence = "response"
	DeliveryStaleResponse DeliveryEvidence = "stale-response"
	DeliveryService       DeliveryEvidence = "service"
	DeliveryStaleService  DeliveryEvidence = "stale-service"
)

func (e DeliveryEvidence) Stale() bool {
	return e == DeliveryStaleService || e == DeliveryStaleResponse
}

func (e DeliveryEvidence) HasService() bool {
	return e == DeliveryService || e == DeliveryStaleService
}

// A complete reply includes its round trip. It can guide nearby sizes without
// qualifying the lane for speculative reads or speed-based rescue.
type ResponseSample struct {
	Bytes    uint64
	Duration time.Duration
}

type partialService struct {
	bytesPerSecond    float64
	firstReceiptDelay time.Duration
	fraction          float64
}

// DeliveryLoad describes network supply, not authenticated plaintext or retained output.
type DeliveryLoad struct {
	RemainingBytes    uint64
	ReservedTime      time.Duration
	Evidence          DeliveryEvidence
	BytesPerSecond    float64
	FirstReceiptDelay time.Duration
	Response          ResponseSample
	overlap           responseOverlap
	partial           partialService
}

// A complete reply can price nearby requests. Once most of the requested
// bytes are outside that observation, latency alone is a bulk forecast.
func (load DeliveryLoad) ExtrapolatesResponse(bytes uint64) bool {
	return (load.Evidence == DeliveryResponse || load.Evidence == DeliveryStaleResponse) &&
		bytes > 2*load.Response.Bytes
}

type DeliveryEstimate struct {
	Evidence DeliveryEvidence
	Duration time.Duration
}

type DeliveryProgress struct {
	RemainingBytes       uint64
	AwaitingFirstReceipt bool
	Completed            bool
	CarrierRetired       bool
	Elapsed              time.Duration
	Silent               time.Duration
	Remaining            DeliveryEstimate
}

type responseOverlap struct {
	base, extra, spacing time.Duration
	bytes                uint64
}

// A repeat of the latest observed pipeline must pay at least the actual
// spacing between replies. Coincident callbacks cannot support extrapolation.
// This projection never grants service evidence or changes reservations.
func (load DeliveryLoad) repeatedResponseTime(bytes uint64) time.Duration {
	pair := load.overlap
	if pair.spacing <= 0 || pair.bytes == 0 {
		return MaximumEstimate
	}
	work := boundedEstimate(max(pair.spacing, pair.extra).Seconds()*float64(bytes)/float64(pair.bytes), MinimumSampleTime)
	return deliveryCost{startup: load.FirstReceiptDelay, work: work}.after(EstimateQueue(load))
}

// Startup can elapse alongside older work. Only receipts retire the
// serial part, even if an earlier request has missed its forecast.
type deliveryCost struct {
	startup, work time.Duration
}

func (cost deliveryCost) after(queue time.Duration) time.Duration {
	return min(MaximumEstimate, max(queue, cost.startup)+cost.work)
}

func requestCost(load DeliveryLoad, bytes uint64) deliveryCost {
	if load.Evidence == DeliveryUnknown {
		return deliveryCost{work: InitialBlockTime}
	}
	if load.Evidence.HasService() {
		return deliveryCost{startup: load.FirstReceiptDelay, work: boundedEstimate(float64(max(bytes, 1))/load.BytesPerSecond, 0)}
	}
	return responseCost(load, bytes, InitialBlockTime)
}

func responseCost(load DeliveryLoad, bytes uint64, limit time.Duration) deliveryCost {
	sample := load.Response
	if sample.Bytes == 0 {
		return deliveryCost{work: max(load.FirstReceiptDelay, InitialBlockTime)}
	}
	scaled := sample.Duration.Seconds() * float64(bytes) / float64(sample.Bytes)
	total := max(load.FirstReceiptDelay, min(max(limit, sample.Duration), boundedEstimate(scaled, MinimumSampleTime)))
	// A small response cannot discount a larger, unobserved reservation.
	var startup time.Duration
	if pair := load.overlap; pair.bytes > 0 && bytes <= sample.Bytes {
		work := boundedEstimate(pair.extra.Seconds()*float64(bytes)/float64(pair.bytes), MinimumSampleTime)
		startup = min(pair.base, max(0, total-work))
	}
	return deliveryCost{startup: startup, work: total - startup}
}

// EstimateForRanking caps extrapolation beyond observed latency. The
// conservative queue reservation must not flatten dissimilar paths into ties.
func EstimateForRanking(load DeliveryLoad, bytes uint64) DeliveryEstimate {
	if load.Response.Bytes == 0 || load.Evidence.HasService() || load.Evidence == DeliveryUnknown {
		return EstimateCompletion(load, bytes)
	}
	// The complete response may have taken much longer than its first
	// fragment. Limit only the cost of the unobserved extra bytes.
	observed := max(load.FirstReceiptDelay, load.Response.Duration)
	own := responseCost(load, bytes, observed+InitialBlockTime)
	estimate := queuedEstimate(load, own)
	partial := load.partial
	if partial.bytesPerSecond == 0 {
		return estimate
	}
	// A tiny tail's inverse rate can grow as 1/bytes. Quadratic weighting
	// makes its influence vanish, especially for sizes beyond the observation.
	weight := partial.fraction * partial.fraction * min(1, float64(load.Response.Bytes)/float64(max(1, bytes)))
	queue := boundedEstimate(float64(load.RemainingBytes)/partial.bytesPerSecond, 0)
	projected := estimateService(partial.bytesPerSecond, bytes, max(queue, partial.firstReceiptDelay))
	estimate.Duration += time.Duration(weight * float64(projected-estimate.Duration))
	return estimate
}

// EstimateQueue counts only bytes still expected from the transport.
func EstimateQueue(load DeliveryLoad) time.Duration {
	if load.RemainingBytes == 0 {
		return 0
	}
	if !load.Evidence.HasService() {
		return min(MaximumEstimate, load.ReservedTime)
	}
	return boundedEstimate(float64(load.RemainingBytes)/load.BytesPerSecond, 0)
}

func EstimateCompletion(load DeliveryLoad, bytes uint64) DeliveryEstimate {
	return queuedEstimate(load, requestCost(load, bytes))
}

func queuedEstimate(load DeliveryLoad, own deliveryCost) DeliveryEstimate {
	return DeliveryEstimate{Evidence: load.Evidence, Duration: max(MinimumSampleTime, own.after(EstimateQueue(load)))}
}

func estimateService(rate float64, bytes uint64, delay time.Duration) time.Duration {
	// New response latency overlaps existing transmission, rather than adding
	// another round trip to every block already in the pipeline.
	seconds := delay.Seconds() + float64(max(bytes, 1))/rate
	return boundedEstimate(seconds, MinimumSampleTime)
}

// FitsReadAhead admits spare capacity only when it should finish before consumption.
func FitsReadAhead(estimate DeliveryEstimate, bytes, distance uint64, aggregateRate float64) bool {
	return distance > 0 && estimate.Evidence == DeliveryService && aggregateRate > 0 &&
		estimate.Duration.Seconds() <= float64(distance)*float64(bytes)/aggregateRate
}

func CompareDelivery(left, right DeliveryEstimate) int {
	if (left.Evidence == DeliveryUnknown) == (right.Evidence == DeliveryUnknown) {
		return 0
	}
	if left.Evidence != DeliveryUnknown {
		return -1
	}
	return 1
}

func boundedEstimate(seconds float64, minimum time.Duration) time.Duration {
	return time.Duration(min(max(seconds, minimum.Seconds()), MaximumEstimate.Seconds()) * float64(time.Second))
}

// ConservativeDuration permits bounded revalidation without treating old capacity as current.
func ConservativeDuration(estimate DeliveryEstimate) time.Duration {
	if estimate.Evidence.Stale() {
		return min(MaximumEstimate, estimate.Duration*StaleEvidenceCostFactor)
	}
	return estimate.Duration
}

func Cost(estimate time.Duration, factor float64) float64 { return float64(estimate) * factor }
