use super::{indeterminate_pill_span, smooth_progress_fraction};
use std::time::Duration;

#[test]
fn indeterminate_span_is_centered_and_static_when_still() {
    let first = indeterminate_pill_span(0.1, true);
    let second = indeterminate_pill_span(0.8, true);
    assert_eq!(first, second);
    assert!(first.0 > 0.0 && first.0 + first.1 < 1.0);
}

#[test]
fn indeterminate_span_sweeps_smoothly_across_track() {
    let (start_0, width_0) = indeterminate_pill_span(0.0, false);
    let (start_mid, width_mid) = indeterminate_pill_span(0.5, false);
    let (start_1, width_1) = indeterminate_pill_span(1.0, false);

    assert!((start_0 + width_0).abs() < 1e-4);
    assert!(width_mid > width_0);
    assert!(start_mid > 0.0 && start_mid + width_mid < 1.0);
    assert!((start_1 - 1.0).abs() < 1e-4);
    assert!((width_1 - width_0).abs() < 1e-4);
}

#[test]
fn smooth_progress_eases_and_settles_without_overshoot() {
    let duration = Duration::from_millis(200);
    let (start, done_start) = smooth_progress_fraction(0.2, 0.8, Duration::ZERO, duration);
    assert!(!done_start);
    assert!((start - 0.2).abs() < 1e-5);

    let (mid, done_mid) = smooth_progress_fraction(0.2, 0.8, Duration::from_millis(100), duration);
    assert!(!done_mid);
    // Ease-out cubic progresses faster than linear at the midpoint.
    assert!(mid > 0.5 && mid < 0.8);

    let (end, done_end) = smooth_progress_fraction(0.2, 0.8, duration, duration);
    assert!(done_end);
    assert!((end - 0.8).abs() < 1e-5);
}
