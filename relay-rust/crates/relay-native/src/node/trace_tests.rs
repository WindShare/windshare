use super::*;
use std::time::Duration;
use tokio::time::advance;

#[tokio::test(start_paused = true)]
async fn resume_keeps_history_but_grace_expiry_and_stop_retire_it() {
    let metrics = Metrics::default();
    let registrations = metrics.registrations();
    let share = ShareId::new([1; 12]).unwrap();
    let mut trace = NodeTrace::new(metrics.clone());
    trace.phase_changed(share, Phase::Reserved);
    trace.phase_changed(share, Phase::Activating);
    advance(Duration::from_hours(1)).await;
    assert_eq!(registrations.summary().published, 0);
    trace.phase_changed(share, Phase::Published);
    assert_eq!(registrations.summary().idle.h1, 0);
    assert_eq!(registrations.summary().idle.m6, 0);
    advance(Duration::from_mins(6)).await;
    trace.phase_changed(share, Phase::Grace);
    assert_eq!(registrations.summary().idle.m6, 0);
    trace.phase_changed(share, Phase::Activating);
    trace.phase_changed(share, Phase::Published);
    assert_eq!(registrations.summary().idle.m6, 1);
    registrations.activate(share);
    assert_eq!(registrations.summary().first_activations.m6, 1);
    assert_eq!(registrations.summary().first_activations.m10, 0);
    registrations.last_session_ended(share);
    advance(Duration::from_hours(1)).await;
    trace.phase_changed(share, Phase::Grace);
    assert_eq!(registrations.summary().idle.h1, 0);
    trace.phase_changed(share, Phase::Activating);
    assert_eq!(registrations.summary().published, 0);
    trace.phase_changed(share, Phase::Published);
    assert_eq!(registrations.summary().idle.h1, 1);
    registrations.activate(share);
    assert_eq!(registrations.summary().repeat_activations.h1, 1);
    trace.phase_changed(share, Phase::Grace);
    registrations.last_session_ended(share);
    trace.phase_changed(share, Phase::Vacant);

    trace.phase_changed(share, Phase::Published);
    assert_eq!(registrations.summary().idle.m6, 0);
    advance(Duration::from_hours(1)).await;
    registrations.activate(share);
    assert_eq!(registrations.summary().first_activations.m6, 2);
    assert_eq!(registrations.summary().first_activations.m10, 1);
    assert_eq!(registrations.summary().first_activations.h1, 1);
    trace.phase_changed(share, Phase::Stopping);
    assert_eq!(registrations.summary().published, 0);
}
