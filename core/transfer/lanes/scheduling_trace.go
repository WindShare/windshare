package lanes

import (
	"time"

	diag "github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/lanescheduling"
)

// Reranking can erase why we waited despite spare credit. The rest of the
// queue time can have unrelated causes, so retain just the first decision.
type creditWait struct {
	after                        time.Duration
	preferred, available, ranked Identity
	frontier                     lanescheduling.FrontierComparison
}

func (p *pendingAdmission) observeCreditWait(ordered []*laneState, primary laneChoice, now time.Time) {
	for _, spare := range ordered {
		if spare != primary.lane && spare.capacity.kind == capacityReady && spare.receive.Available() {
			p.firstCreditWait = &creditWait{
				after: now.Sub(p.queuedAt), preferred: primary.lane.identity, available: spare.identity,
				ranked: ordered[0].identity, frontier: primary.frontier,
			}
			return
		}
	}
}

type rescueTrace struct {
	primarySequence uint64
	trigger         lanescheduling.RescueReason
	firstBlocker    string
}

// Subsequent polls can change eligibility. Keep the first obstacle until
// the attempt is dispatched or withdrawn instead of logging each poll.
func (p *pendingAdmission) blockRescue(reason string) {
	if p.rescueTrace != nil && p.rescueTrace.firstBlocker == "" {
		p.rescueTrace.firstBlocker = reason
	}
}

// Snapshot mutable lane state under the allocation lock, then build records
// after release. Sequence numbers are session-local and may have gaps when
// the primary wins before an admitted rescue can start.
type dispatchTrace struct {
	sequence        uint64
	load            lanescheduling.DeliveryLoad
	pendingBytes    uint64
	rate            float64
	ranked          Identity
	frontier        lanescheduling.FrontierComparison
	waited          time.Duration
	firstCreditWait *creditWait
	rescue          *rescueTrace
}

func (t *dispatchTrace) recordChoice(p *pendingAdmission, ranked Identity, frontier lanescheduling.FrontierComparison, now time.Time) {
	t.ranked, t.frontier = ranked, frontier
	t.waited, t.firstCreditWait = now.Sub(p.queuedAt), p.firstCreditWait
	t.rescue = p.rescueTrace
}

func (s *Set) emitLaneEvent(name string, lane Identity, fields diag.Fields) {
	s.diagnostics.Emit(diag.New(name, fields).Correlate(diag.Fields{
		"protocol_session_id": diag.Identity(s.sessionID[:]),
		"lane_id":             diag.Number(float64(lane.ID)), "lane_epoch": diag.Number(float64(lane.Epoch)),
	}))
}

func recordRanking(fields diag.Fields, ranked Identity, comparison lanescheduling.FrontierComparison) {
	fields["ranked_lane_id"] = diag.Number(float64(ranked.ID))
	fields["ranked_lane_epoch"] = diag.Number(float64(ranked.Epoch))
	if comparison.Basis != "" {
		fields["frontier_basis"] = diag.Text(string(comparison.Basis))
		fields["frontier_current_ms"] = diag.Millis(comparison.Current)
		// Measured startup protects against a trial with no bulk estimate.
		if comparison.Basis != lanescheduling.ProtectMeasured {
			fields["frontier_trial_ms"] = diag.Millis(comparison.Trial)
		}
	}
}

func (w *creditWait) value() diag.Value {
	fields := diag.Fields{
		"after_ms": diag.Millis(w.after),
		"lane_id":  diag.Number(float64(w.preferred.ID)), "lane_epoch": diag.Number(float64(w.preferred.Epoch)),
		"available_lane_id": diag.Number(float64(w.available.ID)), "available_lane_epoch": diag.Number(float64(w.available.Epoch)),
	}
	recordRanking(fields, w.ranked, w.frontier)
	return diag.Object(fields)
}

func (s *Set) traceDispatch(a *laneAdmission, bytes uint64) {
	t := a.trace
	unqueued, overlap := a.permit.Reservation()
	fields := diag.Fields{
		"dispatch_sequence": diag.Uint(t.sequence), "route": diag.Text(a.route.DiagnosticName()),
		"purpose": diag.Text(string(a.purpose)), "expected_ms": diag.Millis(a.expected.Duration),
		"delivery_evidence": diag.Text(string(a.expected.Evidence)),
		"pending_bytes":     diag.Uint(t.pendingBytes), "bytes_per_second": diag.Number(t.rate),
		"admission": diag.Object(diag.Fields{
			"waited_ms": diag.Millis(t.waited), "first_receipt_ms": diag.Millis(t.load.FirstReceiptDelay),
			"response_sample_bytes": diag.Uint(t.load.Response.Bytes), "overlap_ms": diag.Millis(overlap),
			"unqueued_ms": diag.Millis(unqueued), "queue_ms": diag.Millis(lanescheduling.EstimateQueue(t.load)),
			"ranking_ms":       diag.Millis(lanescheduling.EstimateForRanking(t.load, bytes).Duration),
			"bytes_per_second": diag.Number(t.load.BytesPerSecond),
		}),
	}
	recordRanking(fields, t.ranked, t.frontier)
	if t.firstCreditWait != nil {
		fields["first_credit_wait"] = t.firstCreditWait.value()
	}
	if a.rescueReason != "" {
		fields["rescue_reason"] = diag.Text(string(a.rescueReason))
		if t.rescue != nil {
			t.rescue.recordContext(fields)
		}
	}
	s.emitLaneEvent("content_scheduling", a.identity, fields)
}

func (r *rescueTrace) recordContext(fields diag.Fields) {
	fields["primary_dispatch_sequence"] = diag.Uint(r.primarySequence)
	if r.firstBlocker != "" {
		fields["rescue_first_blocker"] = diag.Text(r.firstBlocker)
	}
}

func (s *Set) traceWithdrawal(p *pendingAdmission) {
	if p.rescueTrace == nil || !s.diagnostics.Enabled() {
		return
	}
	cause := "cancelled"
	if AttemptSuperseded(p.ctx) {
		cause = "primary-won"
	} else if p.ctx.Err() == nil && p.err != nil {
		cause = "admission-failed"
	}
	fields := diag.Fields{
		"cause": diag.Text(cause), "rescue_trigger": diag.Text(string(p.rescueTrace.trigger)),
		"waited_ms": diag.Millis(s.now().Sub(p.queuedAt)),
	}
	p.rescueTrace.recordContext(fields)
	s.emitLaneEvent("content_rescue_withdrawn", p.rescueOf.identity, fields)
}

func (s *Set) traceDelivery(a *laneAdmission, bytes uint64, elapsed time.Duration) {
	s.emitLaneEvent("content_delivery", a.identity, diag.Fields{
		"dispatch_sequence": diag.Uint(a.trace.sequence), "useful_bytes": diag.Uint(bytes),
		"expected_ms": diag.Millis(a.expected.Duration), "elapsed_ms": diag.Millis(elapsed),
	})
}

func (s *Set) traceBandwidthWait(lane Identity, retryAt time.Time) {
	s.emitLaneEvent("content_bandwidth_wait", lane, diag.Fields{"retry_at": diag.Text(retryAt.UTC().Format(time.RFC3339Nano))})
}
