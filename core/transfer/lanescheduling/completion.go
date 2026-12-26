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

// DeliveryLoad describes network supply, not authenticated plaintext or retained output.
type DeliveryLoad struct {
	RemainingBytes    uint64
	ReservedTime      time.Duration
	Evidence          DeliveryEvidence
	BytesPerSecond    float64
	FirstReceiptDelay time.Duration
	Response          ResponseSample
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

// EstimateUnqueued is the cost this request contributes on its own. Grow
// smoothly beyond a known size, capping extrapolation at the cold forecast.
func EstimateUnqueued(load DeliveryLoad, bytes uint64) time.Duration {
	if load.Evidence == DeliveryUnknown {
		return InitialBlockTime
	}
	if load.Evidence.HasService() {
		return estimateService(load, bytes, load.FirstReceiptDelay)
	}
	sample := load.Response
	if sample.Bytes == 0 {
		return max(load.FirstReceiptDelay, InitialBlockTime)
	}
	scaled := sample.Duration.Seconds() * float64(bytes) / float64(sample.Bytes)
	limit := max(InitialBlockTime, sample.Duration)
	return max(load.FirstReceiptDelay, min(limit, boundedEstimate(scaled, MinimumSampleTime)))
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
	if !load.Evidence.HasService() {
		return queuedResponse(load, EstimateUnqueued(load, bytes))
	}
	return DeliveryEstimate{Evidence: load.Evidence, Duration: estimateService(load, bytes, max(EstimateQueue(load), load.FirstReceiptDelay))}
}

func queuedResponse(load DeliveryLoad, own time.Duration) DeliveryEstimate {
	return DeliveryEstimate{Evidence: load.Evidence, Duration: min(MaximumEstimate, max(MinimumSampleTime, EstimateQueue(load)+own))}
}

func estimateService(load DeliveryLoad, bytes uint64, delay time.Duration) time.Duration {
	// New response latency overlaps existing transmission, rather than adding
	// another round trip to every block already in the pipeline.
	seconds := delay.Seconds() + float64(max(bytes, 1))/load.BytesPerSecond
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
