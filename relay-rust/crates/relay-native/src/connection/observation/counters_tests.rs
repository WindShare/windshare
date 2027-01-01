use super::*;
use tokio::time::advance;

#[tokio::test(start_paused = true)]
async fn samples_are_bounded_by_cause_and_node_with_a_monotonic_refill() {
    let totals = Counters::default();
    assert!(totals.permit(Incident::Read));
    assert!(!totals.permit(Incident::Read));
    assert!(totals.permit(Incident::ReceiverLoss));
    assert!(!totals.permit(Incident::ReceiverLoss));
    assert!(totals.permit(Incident::SenderLoss));
    assert!(Counters::default().permit(Incident::Read));
    advance(SAMPLE_INTERVAL).await;
    assert!(totals.permit(Incident::Read));
    assert_eq!(totals.suppressed.get(), 2);
}
