package lanescheduling

import "time"

const receiveAhead = 250 * time.Millisecond

// A first receipt grants local credit without authorizing cross-lane speed
// comparisons. Between streams a previous rate only warrants one extra delay.
func receiveAheadBytes(samples *deliverySamples, streaming bool) float64 {
	if !samples.lastService.IsZero() {
		slack := receiveAhead
		if !streaming {
			slack = min(samples.baseDelay, slack)
		}
		return samples.rate * (samples.baseDelay + slack).Seconds()
	}
	first := samples.firstReceipt
	if first.Bytes == 0 {
		return 0
	}
	credit := float64(first.Bytes) * (samples.baseDelay + receiveAhead).Seconds() / first.Duration.Seconds()
	run := samples.run
	if run.creditBytes == 0 {
		return credit
	}
	// Grow by at most one completed reply per overlap. Slower spacing
	// immediately limits the grant to one response delay of traffic.
	pipeline := float64(run.creditStep) * samples.baseDelay.Seconds() / max(MinimumSampleTime, run.spacing).Seconds()
	return max(credit, min(float64(run.creditBytes), pipeline))
}
